package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestAutoPause(t *testing.T) {
	now := time.Unix(1000, 0)
	lag := int64(0)
	var reasons []string
	a := &AutoPause{AfterErrors: 3, LagBytes: 100, For: 30 * time.Second,
		Lag:   func(context.Context) (int64, error) { return lag, nil },
		Pause: func(_ context.Context, r string) (bool, error) { reasons = append(reasons, r); return true, nil },
		Now:   func() time.Time { return now }}
	ctx := context.Background()
	bad := Result{Err: errors.New("blue is down")}
	a.Observe(ctx, bad)
	a.Observe(ctx, bad)
	a.Observe(ctx, Result{}) // a good pass starts the count again
	a.Observe(ctx, bad)
	a.Observe(ctx, bad)
	if len(reasons) != 0 {
		t.Fatalf("paused early: %v", reasons)
	}
	a.Observe(ctx, Result{Err: errors.New("x"), Stale: true}) // not counted, not reset
	a.Observe(ctx, bad)
	if len(reasons) != 1 || !strings.Contains(reasons[0], "3 runner passes") || !strings.Contains(reasons[0], "blue is down") {
		t.Fatalf("reasons: %v", reasons)
	}
	a.Observe(ctx, bad) // still failing: not paused twice
	if len(reasons) != 1 {
		t.Fatalf("paused twice: %v", reasons)
	}
	a.Observe(ctx, Result{}) // recovered; a later failure may pause again
	lag = 500
	a.Observe(ctx, Result{})
	now = now.Add(29 * time.Second)
	a.Observe(ctx, Result{})
	if len(reasons) != 1 {
		t.Fatalf("lag paused before its time: %v", reasons)
	}
	lag = 50 // a dip under the limit starts the clock again
	a.Observe(ctx, Result{})
	lag = 500
	a.Observe(ctx, Result{})
	now = now.Add(31 * time.Second)
	a.Observe(ctx, Result{})
	if len(reasons) != 2 || !strings.Contains(reasons[1], "500 bytes behind") {
		t.Fatalf("reasons: %v", reasons)
	}
}

func TestAutoPauseKeepsTryingWhenTheStoreRefuses(t *testing.T) {
	calls := 0
	a := &AutoPause{AfterErrors: 1, Pause: func(context.Context, string) (bool, error) { calls++; return false, errors.New("store down") }}
	bad := Result{Err: errors.New("e")}
	a.Observe(context.Background(), bad)
	a.Observe(context.Background(), bad)
	if calls != 2 {
		t.Fatalf("%d attempts, want 2", calls)
	}
}
