package postgres

import (
	"context"
	"errors"
	"sync"
	"testing"
)

func TestRampInTheStore(t *testing.T) {
	ctx := context.Background()
	dsn := newStore(t)
	s := mustOpen(t, dsn, 0, nil)
	other := mustOpen(t, dsn, 0, nil)

	// A store made before the ramp existed has none, and says so without an error.
	if _, ok, err := s.RampGet(ctx); ok || err != nil {
		t.Fatalf("empty store: %v %v", ok, err)
	}
	if _, err := s.RampPause(ctx, true, "x", "me"); !errors.Is(err, ErrNoRamp) {
		t.Fatalf("pause without a ramp: %v", err)
	}
	if h, err := s.RampHistory(ctx, 10); err != nil || len(h) != 0 {
		t.Fatalf("history of nothing: %v %v", h, err)
	}

	// Two first sets at once: the tables are made once and both land.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, st := range []*Store{s, other} {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := st.RampSet(ctx, "5\n", "a", "first", false); errs <- err }()
	}
	wg.Wait()
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	st, ok, err := other.RampGet(ctx)
	if err != nil || !ok || st.Version != 2 || st.Config != "5\n" || st.Paused {
		t.Fatalf("after two sets: %+v %v %v", st, ok, err)
	}

	v, err := s.RampSet(ctx, "25\nacme = green\n", "ann", "step two", false)
	if err != nil || v != 3 {
		t.Fatalf("set: %d %v", v, err)
	}
	// Pause: once, with the first reason kept; changes are refused, unless forced.
	if ch, err := s.RampPause(ctx, true, "lag", "runner"); err != nil || !ch {
		t.Fatalf("pause: %v %v", ch, err)
	}
	if ch, err := other.RampPause(ctx, true, "other reason", "bob"); err != nil || ch {
		t.Fatalf("second pause: %v %v", ch, err)
	}
	st, _, _ = s.RampGet(ctx)
	if !st.Paused || st.Reason != "lag" || st.By != "runner" || st.Version != 4 || st.Config != "25\nacme = green\n" {
		t.Fatalf("paused state: %+v", st)
	}
	if _, err := s.RampSet(ctx, "50\n", "ann", "", false); !errors.Is(err, ErrRampPaused) {
		t.Fatalf("set while paused: %v", err)
	}
	if v, err := s.RampSet(ctx, "0\n", "ann", "back out", true); err != nil || v != 5 {
		t.Fatalf("forced set: %d %v", v, err)
	}
	if st, _, _ = s.RampGet(ctx); !st.Paused || st.Config != "0\n" {
		t.Fatalf("a forced set must leave the ramp paused: %+v", st)
	}
	if ch, err := s.RampPause(ctx, false, "", "ann"); err != nil || !ch {
		t.Fatalf("resume: %v %v", ch, err)
	}
	if st, _, _ = s.RampGet(ctx); st.Paused || st.Reason != "" || st.Version != 6 {
		t.Fatalf("resumed state: %+v", st)
	}
	h, err := s.RampHistory(ctx, 3)
	if err != nil || len(h) != 3 || h[0].Action != "resume" || h[1].Action != "set" || h[1].Note != "back out" || h[2].Action != "pause" || h[2].Note != "lag" {
		t.Fatalf("history: %+v %v", h, err)
	}
}
