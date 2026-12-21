// Package runner runs the background work that keeps pins from outliving their
// usefulness: releasing pins once replication has caught up, and reaping dead
// proxies. Proxies send their own heartbeats.
package runner

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/reap"
	"github.com/apjapj/walpin/internal/release"
)

// Config is what the runner needs. All fields except Logf and Interval are
// required.
type Config struct {
	Store     pin.Store
	Positions release.Positions
	Fencer    reap.Fencer
	// Recorder, if set and the store is a pin.Epochal, records on the clusters
	// which store server the runner reaches, before each pass.
	Recorder StoreRecorder
	// Pruner, if set, removes records of ended backends every PruneEvery
	// (default 1m). Its failures are logged and stop nothing else.
	Pruner     Pruner
	PruneEvery time.Duration
	// Interval between passes. Default 1s.
	Interval time.Duration
	// Logf receives one line per event, except that releases are summed. Nil
	// discards.
	Logf func(format string, args ...any)
	// ReportEvery is the least time between two lines about released pins
	// (default 1m). Reaped records are logged at once.
	ReportEvery time.Duration
	// Drain, if set, drains busy tenants that never release on their own. The
	// store must implement pin.Inspector.
	Drain *DrainConfig
	// DrainStats, if set, counts the drains.
	DrainStats *DrainStats
	// HeldStats, if set, tells how long the runner has held every pin back
	// because the store's timeline is not recorded yet.
	HeldStats *HeldStats
	// AfterPass, if set, is called with every pass's result.
	AfterPass func(context.Context, Result)
}

// HeldStats tells whether the runner is holding pins back, and since when.
type HeldStats struct {
	since atomic.Int64 // unix nanoseconds, 0 when not held
}

// Seconds returns how long the runner has been holding pins, 0 if it is not.
func (h *HeldStats) Seconds() float64 {
	t := h.since.Load()
	if t == 0 {
		return 0
	}
	return time.Since(time.Unix(0, t)).Seconds()
}

func (h *HeldStats) set(held bool, now time.Time) {
	if h == nil {
		return
	}
	if !held {
		h.since.Store(0)
	} else if h.since.Load() == 0 {
		h.since.Store(now.UnixNano())
	}
}

// StoreRecorder records the pin store's epoch on both clusters.
type StoreRecorder interface {
	RecordStore(ctx context.Context, e pin.Epoch) error
	// Settled reports whether a cluster has already let e run.
	Settled(ctx context.Context, e pin.Epoch) bool
}

// record returns the error of recording the store's epoch, if there is one to
// record, and whether pins must be held: until the epoch is let run, the store
// may lack pins and positions.
func record(ctx context.Context, cfg Config) (hold bool, err error) {
	es, ok := cfg.Store.(pin.Epochal)
	if !ok || cfg.Recorder == nil {
		return false, nil
	}
	e, err := es.Epoch(ctx)
	if err != nil {
		return true, err
	}
	if err := cfg.Recorder.RecordStore(ctx, e); err != nil {
		return !cfg.Recorder.Settled(ctx, e), err
	}
	return false, nil
}

// Pruner removes records that no longer protect anything.
type Pruner interface {
	Prune(ctx context.Context) (int, error)
}

// Result is what one pass did.
type Result struct {
	Released int // pins dropped
	Reaped   int // in-flight records cleared
	Err      error
	// Stale means the runner reached an out-of-date store and did nothing.
	Stale bool
	// Held means the store's timeline is not recorded yet, so no pin was
	// released.
	Held bool
}

// Pass runs one release pass and one reap pass. A failure in one does not stop
// the other. Neither runs on a store whose timeline no cluster has let run.
func Pass(ctx context.Context, cfg Config) Result {
	var r Result
	var errs []error
	unrecorded := false
	hold, err := record(ctx, cfg)
	if errors.Is(err, pin.ErrStaleStore) {
		// Condemning from an old store would fence live proxies.
		return Result{Err: err, Stale: true}
	} else if err != nil {
		// A cluster being down must not stop the other side's releases.
		errs, unrecorded = append(errs, err), true
	}
	if hold {
		r.Held = true
	} else {
		n, err := release.Once(ctx, cfg.Store, cfg.Positions)
		r.Released = n
		if err != nil {
			errs = append(errs, fmt.Errorf("release: %w", err))
		}
	}
	// Reaping fences proxies, so not while the store's standing is unknown.
	m, err := 0, error(nil)
	if !unrecorded {
		m, err = reap.Once(ctx, cfg.Store, cfg.Fencer)
	}
	r.Reaped = m
	if err != nil {
		errs = append(errs, fmt.Errorf("reap: %w", err))
	}
	switch len(errs) {
	case 0:
	case 1:
		r.Err = errs[0]
	case 2:
		r.Err = fmt.Errorf("%w; %w", errs[0], errs[1])
	default:
		r.Err = fmt.Errorf("%w; %w; %w", errs[0], errs[1], errs[2])
	}
	return r
}

// Run repeats Pass every Interval until ctx ends, then returns nil. Failures
// are logged, not fatal: a cluster being down must not stop the other side's
// pins from being released. A repeated identical failure is logged once, and
// recovery is logged.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Interval <= 0 {
		cfg.Interval = time.Second
	}
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	var dr *drainer
	if cfg.Drain != nil {
		dr = newDrainer(*cfg.Drain, cfg.DrainStats)
		defer dr.wait()
	}
	if cfg.PruneEvery <= 0 {
		cfg.PruneEvery = time.Minute
	}
	if cfg.ReportEvery <= 0 {
		cfg.ReportEvery = time.Minute
	}
	var last, lastPrune string
	var pruned, reported, heldSince, heldLogged time.Time
	var released int // since the last report
	report := func() {
		if released > 0 {
			logf("released %d pins", released)
			released, reported = 0, time.Now()
		}
	}
	defer report()
	t := time.NewTicker(cfg.Interval)
	defer t.Stop()
	for {
		r := Pass(ctx, cfg)
		released += r.Released
		if cfg.AfterPass != nil {
			cfg.AfterPass(ctx, r)
		}
		if ctx.Err() != nil {
			return nil
		}
		if dr != nil && !r.Stale && !r.Held {
			if err := dr.pass(ctx, cfg.Store, cfg.Positions, logf); err != nil {
				r.Err = errors.Join(r.Err, err)
			}
		}
		if time.Since(reported) >= cfg.ReportEvery {
			report()
		}
		now := time.Now()
		cfg.HeldStats.set(r.Held, now)
		switch {
		case r.Held && heldSince.IsZero():
			heldSince, heldLogged = now, now
			logf("holding every pin and drain until the store's timeline is recorded")
		case r.Held && now.Sub(heldLogged) >= cfg.ReportEvery:
			heldLogged = now
			logf("still holding every pin and drain after %s: %v", now.Sub(heldSince).Round(time.Second), r.Err)
		case !r.Held && !heldSince.IsZero():
			logf("timeline recorded after %s; pins are released again", now.Sub(heldSince).Round(time.Second))
			heldSince = time.Time{}
		}
		if r.Reaped > 0 {
			logf("reaped %d records", r.Reaped)
		}
		switch {
		case r.Err != nil && r.Err.Error() != last:
			last = r.Err.Error()
			logf("error: %v", r.Err)
		case r.Err == nil && last != "":
			last = ""
			logf("recovered")
		}
		if cfg.Pruner != nil && time.Since(pruned) >= cfg.PruneEvery {
			pruned = time.Now()
			_, err := cfg.Pruner.Prune(ctx)
			switch {
			case ctx.Err() != nil:
				return nil
			case err != nil && err.Error() != lastPrune:
				lastPrune = err.Error()
				logf("error: prune: %v", err)
			case err == nil && lastPrune != "":
				lastPrune = ""
				logf("prune recovered")
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}
