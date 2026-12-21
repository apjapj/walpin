package proxy

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestTenantCaps(t *testing.T) {
	ctx := context.Background()
	// No limit: nothing is kept.
	off := &tenantCaps{}
	free, err := off.take(ctx, "a")
	if err != nil || off.m != nil {
		t.Fatal(err, off.m)
	}
	free()

	c := &tenantCaps{max: 3, wait: 50 * time.Millisecond}
	var open, most atomic.Int32
	var wg sync.WaitGroup
	// Never more than max at once for one tenant, and another tenant is not held up.
	long := &tenantCaps{max: 3, wait: 10 * time.Second}
	for range 60 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			free, err := long.take(ctx, "busy")
			if err != nil {
				t.Error(err)
				return
			}
			n := open.Add(1)
			for {
				m := most.Load()
				if n <= m || most.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(2 * time.Millisecond)
			open.Add(-1)
			free()
		}()
	}
	start := time.Now()
	free, err = long.take(ctx, "quiet")
	if err != nil || time.Since(start) > time.Second {
		t.Fatalf("another tenant waited: %v %v", err, time.Since(start))
	}
	free()
	wg.Wait()
	if most.Load() != 3 {
		t.Fatalf("%d open at once, want 3", most.Load())
	}
	if long.waits.Load() == 0 {
		t.Fatal("nothing waited")
	}
	long.mu.Lock()
	left := len(long.m)
	long.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d tenants still kept after all ended", left)
	}

	// Full for longer than the wait: an error that names the flags.
	var frees []func()
	for range 3 {
		f, err := c.take(ctx, "a")
		if err != nil {
			t.Fatal(err)
		}
		frees = append(frees, f)
	}
	if _, err := c.take(ctx, "a"); err == nil || !strings.Contains(err.Error(), "-tenant-max-conns") || c.timeouts.Load() != 1 {
		t.Fatalf("full tenant: %v, %d timeouts", err, c.timeouts.Load())
	}
	// A client that goes away while waiting.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.take(cctx, "a"); err != context.Canceled {
		t.Fatalf("cancelled: %v", err)
	}
	frees[0]()
	f, err := c.take(ctx, "a")
	if err != nil {
		t.Fatalf("after one ended: %v", err)
	}
	for _, f := range append(frees[1:], f) {
		f()
	}
	if len(c.m) != 0 {
		t.Fatalf("%d tenants kept", len(c.m))
	}
}
