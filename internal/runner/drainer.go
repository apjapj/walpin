package runner

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/release"
)

// DrainConfig turns on automatic draining. A tenant whose pin stays put long
// after it should have moved, because it is busy enough never to reach a quiet
// moment, is drained: its new transactions are held briefly so that the pin can
// be released.
type DrainConfig struct {
	// After is how long a pin must have been seen, unchanged, before its tenant
	// is drained. A pin that an ordinary release drops sooner never counts.
	After time.Duration
	// Timeout bounds one drain; the tenant's new transactions wait at most this
	// long. After a drain that failed, the tenant is left alone for After.
	Timeout time.Duration
	// Max is how many tenants may drain at once. Default 1.
	Max int
	// Wants says which cluster the ramp sends a tenant to now. Only a tenant that
	// wants the other cluster is drained: draining one that wants to stay would
	// hold its traffic for nothing.
	Wants func(tenant string) pin.Cluster
	// Paused, if set, is asked before drains are started; while it says true none is.
	Paused func() bool
}

// DrainStats counts drains since the runner started.
type DrainStats struct {
	Started, Done, Failed atomic.Uint64
}

type seenPin struct {
	owner pin.Cluster
	since time.Time
}

// drainer remembers what it has seen between passes.
type drainer struct {
	cfg      DrainConfig
	stats    *DrainStats
	seen     map[string]seenPin
	cooldown map[string]time.Time
	active   map[string]bool
	mu       sync.Mutex
	wg       sync.WaitGroup
}

func newDrainer(cfg DrainConfig, stats *DrainStats) *drainer {
	if cfg.Max <= 0 {
		cfg.Max = 1
	}
	if stats == nil {
		stats = &DrainStats{}
	}
	return &drainer{cfg: cfg, stats: stats, seen: map[string]seenPin{}, cooldown: map[string]time.Time{}, active: map[string]bool{}}
}

// pick updates what has been seen and returns the tenants to drain now, oldest
// pin first, at most room of them.
func (d *drainer) pick(pins []pin.PinInfo, now time.Time, room int) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	live := map[string]bool{}
	type cand struct {
		tenant string
		since  time.Time
	}
	var cands []cand
	for _, p := range pins {
		live[p.Tenant] = true
		s, ok := d.seen[p.Tenant]
		if !ok || s.owner != p.Owner {
			s = seenPin{owner: p.Owner, since: now}
			d.seen[p.Tenant] = s
		}
		switch {
		case now.Sub(s.since) < d.cfg.After:
		case now.Before(d.cooldown[p.Tenant]):
		case d.active[p.Tenant], !p.DrainUntil.IsZero():
		case d.cfg.Wants != nil && d.cfg.Wants(p.Tenant) == p.Owner:
		default:
			cands = append(cands, cand{p.Tenant, s.since})
		}
	}
	for t := range d.seen {
		if !live[t] {
			delete(d.seen, t)
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if !cands[i].since.Equal(cands[j].since) {
			return cands[i].since.Before(cands[j].since)
		}
		return cands[i].tenant < cands[j].tenant
	})
	if room < 0 {
		room = 0
	}
	if len(cands) > room {
		cands = cands[:room]
	}
	out := make([]string, len(cands))
	for i, c := range cands {
		out[i] = c.tenant
	}
	return out
}

// pass starts drains for the tenants that need one. Drains run in the
// background so that releasing and reaping carry on meanwhile.
func (d *drainer) pass(ctx context.Context, s pin.Store, pos release.Positions, logf func(string, ...any)) error {
	if d.cfg.Paused != nil && d.cfg.Paused() {
		return nil
	}
	insp, ok := s.(pin.Inspector)
	if !ok {
		return errors.New("automatic draining needs a store that can be listed")
	}
	snap, err := insp.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("drain: %w", err)
	}
	d.mu.Lock()
	room := d.cfg.Max - len(d.active)
	d.mu.Unlock()
	for _, tenant := range d.pick(snap.Pins, time.Now(), room) {
		d.mu.Lock()
		d.active[tenant] = true
		d.mu.Unlock()
		d.stats.Started.Add(1)
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			start := time.Now()
			err := release.Drain(ctx, s, tenant, pos, d.cfg.Timeout, 20*time.Millisecond)
			d.mu.Lock()
			delete(d.active, tenant)
			if err != nil {
				d.cooldown[tenant] = time.Now().Add(d.cfg.After)
			}
			d.mu.Unlock()
			switch {
			case err == nil:
				d.stats.Done.Add(1)
				logf("drained %s in %s: its pin is released", tenant, time.Since(start).Round(time.Millisecond))
			case ctx.Err() != nil:
			default:
				d.stats.Failed.Add(1)
				logf("drain of %s failed, trying again in %s: %v", tenant, d.cfg.After, err)
			}
		}()
	}
	return nil
}

// wait returns once background drains have ended.
func (d *drainer) wait() { d.wg.Wait() }
