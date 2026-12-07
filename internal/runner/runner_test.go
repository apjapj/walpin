package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
)

type positions struct {
	mu  sync.Mutex
	lsn map[pin.Cluster]pin.LSN
	err map[pin.Cluster]error
}

func (p *positions) Confirmed(_ context.Context, c pin.Cluster) (pin.LSN, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.err[c]; err != nil {
		return 0, err
	}
	return p.lsn[c], nil
}

type noFence struct{}

func (noFence) Fence(context.Context, pin.Cluster, pin.HolderID) (pin.LSN, error) {
	return 0, errors.New("unused")
}

func TestPassReleasesOneSideWhenTheOtherFails(t *testing.T) {
	ctx := context.Background()
	s := pin.NewMemory(0, nil)
	for _, tenant := range []string{"a", "b"} {
		owner := pin.Blue
		if tenant == "b" {
			owner = pin.Green
		}
		_, tx, err := s.Begin(ctx, tenant, owner)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Complete(ctx, tenant, tx, 10); err != nil {
			t.Fatal(err)
		}
	}
	p := &positions{lsn: map[pin.Cluster]pin.LSN{pin.Blue: 100}, err: map[pin.Cluster]error{pin.Green: errors.New("down")}}
	r := Pass(ctx, Config{Store: s, Positions: p, Fencer: noFence{}})
	if r.Released != 1 || r.Err == nil || !strings.Contains(r.Err.Error(), "down") {
		t.Fatalf("%+v", r)
	}
}

func TestRunLogsAnErrorOnceAndRecovery(t *testing.T) {
	p := &positions{lsn: map[pin.Cluster]pin.LSN{}, err: map[pin.Cluster]error{pin.Blue: errors.New("down")}}
	var mu sync.Mutex
	var lines []string
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, Config{Store: pin.NewMemory(0, nil), Positions: p, Fencer: noFence{}, Interval: 5 * time.Millisecond,
			Logf: func(f string, a ...any) { mu.Lock(); lines = append(lines, fmt.Sprintf(f, a...)); mu.Unlock() }})
	}()
	time.Sleep(60 * time.Millisecond)
	p.mu.Lock()
	p.err = nil
	p.mu.Unlock()
	time.Sleep(60 * time.Millisecond)
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "error:") || lines[1] != "recovered" {
		t.Fatalf("log: %q", lines)
	}
}

func TestDrainerPicksOnlyTenantsThatWantToMoveAndHaveWaited(t *testing.T) {
	t0 := time.Unix(1000, 0)
	wants := map[string]pin.Cluster{"stays": pin.Blue, "moves": pin.Green, "older": pin.Green, "fresh": pin.Green, "busy": pin.Green, "draining": pin.Green}
	d := newDrainer(DrainConfig{After: 10 * time.Second, Timeout: time.Second, Max: 2,
		Wants: func(tn string) pin.Cluster { return wants[tn] }}, nil)
	pins := func(names ...string) []pin.PinInfo {
		var out []pin.PinInfo
		for _, n := range names {
			p := pin.PinInfo{Tenant: n, Owner: pin.Blue}
			if n == "draining" {
				p.DrainUntil = t0.Add(time.Hour)
			}
			out = append(out, p)
		}
		return out
	}
	// First sighting: nobody has waited yet.
	if got := d.pick(pins("older"), t0, 5); len(got) != 0 {
		t.Fatalf("picked %v on first sight", got)
	}
	got := d.pick(pins("older", "stays", "moves", "draining"), t0.Add(6*time.Second), 5)
	if len(got) != 0 {
		t.Fatalf("picked %v before After", got)
	}
	// "fresh" appears now; "older" and "moves" have waited, "stays" does not
	// want to move, "draining" is already being drained.
	got = d.pick(pins("older", "stays", "moves", "draining", "fresh"), t0.Add(11*time.Second), 5)
	if fmt.Sprint(got) != "[older]" { // moves was first seen at +6s: not yet
		t.Fatalf("picked %v, want [older]", got)
	}
	got = d.pick(pins("older", "stays", "moves", "draining", "fresh"), t0.Add(17*time.Second), 1)
	if len(got) != 1 {
		t.Fatalf("room 1 picked %v", got)
	}
	// A pin that goes away and comes back starts its wait again.
	d.pick(nil, t0.Add(20*time.Second), 5)
	if got := d.pick(pins("older"), t0.Add(21*time.Second), 5); len(got) != 0 {
		t.Fatalf("a re-pinned tenant was picked at once: %v", got)
	}
	// A tenant that moved to the other owner starts again too.
	d.pick(pins("older"), t0.Add(40*time.Second), 5)
	moved := []pin.PinInfo{{Tenant: "older", Owner: pin.Green}}
	wants["older"] = pin.Blue
	if got := d.pick(moved, t0.Add(41*time.Second), 5); len(got) != 0 {
		t.Fatalf("picked after owner change: %v", got)
	}
	// After a failed drain the tenant is left alone.
	d.cooldown["older"] = t0.Add(time.Hour)
	if got := d.pick(moved, t0.Add(100*time.Second), 5); len(got) != 0 {
		t.Fatalf("picked during cooldown: %v", got)
	}
}
