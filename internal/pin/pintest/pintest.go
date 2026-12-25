// Package pintest is the conformance suite every pin.Store must pass.
package pintest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
)

// Factory returns two handles on one new, empty store, as two proxies would hold
// them. A store that cannot be shared returns the same handle twice.
type Factory func(t *testing.T, minHold time.Duration, now func() time.Time) (a, b pin.Store)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type harness struct {
	t    *testing.T
	ctx  context.Context
	a, b pin.Store
	c    *clock
}

func setup(t *testing.T, f Factory, minHold time.Duration) *harness {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	c := &clock{t: time.Unix(1_000_000, 0)}
	a, b := f(t, minHold, c.Now)
	return &harness{t: t, ctx: ctx, a: a, b: b, c: c}
}

func (h *harness) begin(s pin.Store, want pin.Cluster, preferred pin.Cluster) pin.Token {
	h.t.Helper()
	owner, tx, err := s.Begin(h.ctx, "acme", preferred)
	if err != nil {
		h.t.Fatal(err)
	}
	if owner != want {
		h.t.Fatalf("owner = %s, want %s", owner, want)
	}
	return tx
}

func (h *harness) complete(s pin.Store, tx pin.Token, lsn pin.LSN) {
	h.t.Helper()
	if err := s.Complete(h.ctx, "acme", tx, lsn); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) release(s pin.Store, owner pin.Cluster, confirmed pin.LSN, want int) {
	h.t.Helper()
	n, err := s.Release(h.ctx, owner, confirmed)
	if err != nil || n != want {
		h.t.Fatalf("Release(%s, %d) = %d, %v; want %d", owner, confirmed, n, err, want)
	}
}

func (h *harness) startDrain(s pin.Store, lease time.Duration) pin.DrainID {
	h.t.Helper()
	id, _, pinned, err := s.StartDrain(h.ctx, "acme", lease)
	if err != nil || !pinned {
		h.t.Fatalf("StartDrain: pinned %v, %v", pinned, err)
	}
	return id
}

func (h *harness) finishDrain(s pin.Store, id pin.DrainID, confirmed pin.LSN, want bool) {
	h.t.Helper()
	ok, err := s.FinishDrain(h.ctx, "acme", id, confirmed)
	if err != nil || ok != want {
		h.t.Fatalf("FinishDrain = %v, %v; want %v", ok, err, want)
	}
}

func (h *harness) held(s pin.Store) {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.ctx, 50*time.Millisecond)
	defer cancel()
	if _, _, err := s.Begin(ctx, "acme", pin.Green); !errors.Is(err, context.DeadlineExceeded) {
		h.t.Fatalf("Begin during drain: %v, want it held", err)
	}
}

// Run runs the suite.
func Run(t *testing.T, f Factory) {
	t.Run("PinHeldUntilReplicated", func(t *testing.T) {
		h := setup(t, f, time.Second)
		first := h.begin(h.a, pin.Blue, pin.Blue)
		second := h.begin(h.b, pin.Blue, pin.Green)
		h.complete(h.a, first, 200)
		h.c.Add(time.Minute)
		h.release(h.b, pin.Blue, 1000, 0) // in flight
		h.complete(h.b, second, 100)      // must not lower the position
		if err := h.a.Complete(h.ctx, "acme", second, 100); !errors.Is(err, pin.ErrUnknownToken) {
			t.Fatalf("double complete: %v", err)
		}
		h.release(h.a, pin.Blue, 1000, 0) // minimum hold
		h.c.Add(time.Second)
		h.release(h.a, pin.Blue, 199, 0)
		h.release(h.a, pin.Green, 1000, 0)
		h.release(h.a, pin.Blue, 200, 1)
		h.begin(h.b, pin.Green, pin.Green)
	})

	t.Run("InFlightCounts", func(t *testing.T) {
		h := setup(t, f, time.Second)
		busy, ok := h.a.(pin.Busy)
		if !ok {
			t.Skip("the store does not count one tenant's transactions")
		}
		count := func(want int) {
			t.Helper()
			if n, err := busy.InFlight(h.ctx, "acme"); err != nil || n != want {
				t.Fatalf("InFlight = %d, %v; want %d", n, err, want)
			}
		}
		count(0)
		first := h.begin(h.a, pin.Blue, pin.Blue)
		second := h.begin(h.b, pin.Blue, pin.Blue)
		count(2)
		h.complete(h.a, first, 100)
		count(1)
		if err := h.b.CompleteRead(h.ctx, "acme", second); err != nil {
			t.Fatal(err)
		}
		count(0)
	})

	t.Run("ReadsDoNotExtendPin", func(t *testing.T) {
		h := setup(t, f, time.Second)
		h.complete(h.a, h.begin(h.a, pin.Blue, pin.Blue), 100)
		h.c.Add(time.Second)
		r := h.begin(h.b, pin.Blue, pin.Green)
		h.release(h.a, pin.Blue, 100, 0)
		if err := h.b.CompleteRead(h.ctx, "acme", r); err != nil {
			t.Fatal(err)
		}
		if err := h.b.CompleteRead(h.ctx, "acme", r); !errors.Is(err, pin.ErrUnknownToken) {
			t.Fatalf("double complete: %v", err)
		}
		h.release(h.a, pin.Blue, 100, 1)
	})

	t.Run("ConcurrentFirstWritesAgree", func(t *testing.T) {
		h := setup(t, f, 0)
		for round := range 20 {
			tenant := fmt.Sprint("tenant-", round)
			owners := make([]pin.Cluster, 16)
			errs := make([]error, len(owners))
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range owners {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					s := []pin.Store{h.a, h.b}[i%2]
					owners[i], _, errs[i] = s.Begin(h.ctx, tenant, []pin.Cluster{pin.Blue, pin.Green}[i%2])
				}()
			}
			close(start)
			wg.Wait()
			if err := errors.Join(errs...); err != nil {
				t.Fatal(err)
			}
			for _, o := range owners {
				if o != owners[0] {
					t.Fatalf("%s: split ownership %v", tenant, owners)
				}
			}
		}
	})

	t.Run("DrainHoldsThenMoves", func(t *testing.T) {
		h := setup(t, f, time.Hour)
		running := h.begin(h.a, pin.Blue, pin.Blue)
		id := h.startDrain(h.a, time.Minute)
		h.held(h.b)
		if _, _, _, err := h.b.StartDrain(h.ctx, "acme", time.Minute); !errors.Is(err, pin.ErrDraining) {
			t.Fatalf("second drain: %v", err)
		}
		h.finishDrain(h.a, id, 50, false) // in flight
		h.complete(h.a, running, 50)
		h.release(h.b, pin.Blue, 1000, 0)
		h.finishDrain(h.a, id, 49, false)
		type result struct {
			owner pin.Cluster
			err   error
		}
		waiter := make(chan result, 1)
		go func() {
			owner, _, err := h.b.Begin(h.ctx, "acme", pin.Green)
			waiter <- result{owner, err}
		}()
		h.finishDrain(h.a, id, 50, true)
		if r := <-waiter; r.err != nil || r.owner != pin.Green {
			t.Fatalf("held transaction: %+v", r)
		}
	})

	t.Run("CancelledDrainLeavesTenant", func(t *testing.T) {
		h := setup(t, f, 0)
		h.complete(h.a, h.begin(h.a, pin.Blue, pin.Blue), 50)
		id := h.startDrain(h.a, time.Minute)
		if err := h.a.CancelDrain(h.ctx, "acme", id); err != nil {
			t.Fatal(err)
		}
		h.finishDrain(h.a, id, 50, false)
		h.begin(h.b, pin.Blue, pin.Green)
	})

	t.Run("DeadDrainerIsExpired", func(t *testing.T) {
		h := setup(t, f, 0)
		h.complete(h.a, h.begin(h.a, pin.Blue, pin.Blue), 50)
		old := h.startDrain(h.a, time.Minute)
		h.c.Add(time.Minute)
		h.finishDrain(h.a, old, 50, false)
		h.complete(h.b, h.begin(h.b, pin.Blue, pin.Green), 50)
		current := h.startDrain(h.b, time.Minute)
		if err := h.a.CancelDrain(h.ctx, "acme", old); err != nil {
			t.Fatal(err)
		}
		h.held(h.a)
		h.finishDrain(h.a, old, 50, false)
		h.finishDrain(h.b, current, 50, true)
	})

	t.Run("DeadHolderIsReaped", func(t *testing.T) {
		h := setup(t, f, 0)
		if h.a.Holder() == h.b.Holder() {
			t.Skip("handles share a holder")
		}
		if err := h.a.Heartbeat(h.ctx, time.Minute); err != nil {
			t.Fatal(err)
		}
		if err := h.b.Heartbeat(h.ctx, time.Hour); err != nil {
			t.Fatal(err)
		}
		lost := h.begin(h.a, pin.Blue, pin.Blue)
		live := h.begin(h.b, pin.Blue, pin.Blue)
		condemned := func(want ...pin.HolderID) {
			t.Helper()
			got, err := h.b.Condemn(h.ctx)
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("Condemn = %v, %v; want %v", got, err, want)
			}
		}
		condemned()
		if in, ok := h.b.(pin.Inspector); ok {
			began := h.c.Now()
			h.c.Add(time.Second)
			snap, err := in.Snapshot(h.ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, holder := range snap.Holders {
				if !holder.OldestBegan.Equal(began) {
					t.Fatalf("holder %s: oldest began %v, want %v", holder.ID, holder.OldestBegan, began)
				}
			}
		}
		if _, err := h.b.Reap(h.ctx, h.a.Holder(), nil); !errors.Is(err, pin.ErrNotCondemned) {
			t.Fatalf("reaped a live holder: %v", err)
		}
		h.c.Add(time.Minute)
		condemned(h.a.Holder())
		condemned(h.a.Holder()) // until reaped
		if _, _, err := h.a.Begin(h.ctx, "other", pin.Blue); !errors.Is(err, pin.ErrFenced) {
			t.Fatalf("condemned Begin: %v", err)
		}
		if err := h.a.Heartbeat(h.ctx, time.Hour); !errors.Is(err, pin.ErrFenced) {
			t.Fatalf("condemned Heartbeat: %v", err)
		}
		if _, err := h.b.Reap(h.ctx, h.a.Holder(), nil); err == nil {
			t.Fatal("reaped without positions")
		}
		n, err := h.b.Reap(h.ctx, h.a.Holder(), map[pin.Cluster]pin.LSN{pin.Blue: 300, pin.Green: 1})
		if n != 1 || err != nil {
			t.Fatalf("Reap = %d, %v; want only the dead holder's record", n, err)
		}
		condemned()
		if err := h.a.Complete(h.ctx, "acme", lost, 10); !errors.Is(err, pin.ErrUnknownToken) {
			t.Fatalf("late Complete: %v", err)
		}
		h.release(h.b, pin.Blue, 1000, 0) // the live holder is still in flight
		h.complete(h.b, live, 100)
		h.release(h.b, pin.Blue, 299, 0)
		h.release(h.b, pin.Blue, 300, 1)
	})

	t.Run("NoHeartbeatIsNeverCondemned", func(t *testing.T) {
		h := setup(t, f, 0)
		h.begin(h.a, pin.Blue, pin.Blue)
		h.c.Add(24 * time.Hour)
		if got, err := h.b.Condemn(h.ctx); len(got) != 0 || err != nil {
			t.Fatalf("Condemn = %v, %v", got, err)
		}
	})

	t.Run("DrainUnpinned", func(t *testing.T) {
		h := setup(t, f, 0)
		if _, _, pinned, err := h.a.StartDrain(h.ctx, "acme", time.Minute); pinned || err != nil {
			t.Fatalf("pinned %v, %v", pinned, err)
		}
	})
}
