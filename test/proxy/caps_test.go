//go:build proxy

package proxy_test

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/proxy"
)

// With TenantMaxConns a tenant's transactions beyond the limit wait for one to
// end, and fail if none does within TenantMaxWait.
func TestTenantMaxConns(t *testing.T) {
	e := setup(t)
	e.addr = e.startProxy(t, func(o *proxy.Options) {
		o.TenantMaxConns = 2
		o.TenantMaxWait = 1500 * time.Millisecond
	})
	conn := func() *pgx.Conn { return e.client(t, pgx.QueryExecModeSimpleProtocol) }
	a, b, c := conn(), conn(), conn()
	for _, x := range []*pgx.Conn{a, b} {
		if _, err := x.Exec(e.ctx, "BEGIN; SELECT 1"); err != nil {
			t.Fatal(err)
		}
	}
	// The third waits, and runs when one of the two ends.
	done := make(chan error, 1)
	start := time.Now()
	go func() { _, err := c.Exec(e.ctx, "SELECT 1"); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("a third transaction ran beside two open ones: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := a.Exec(e.ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the third transaction after one ended: %v", err)
	}
	t.Logf("the third transaction waited %v for a place", time.Since(start).Round(time.Millisecond))

	// Two open again (b, and a new one); nobody ends: the next fails after the wait.
	if _, err := a.Exec(e.ctx, "BEGIN; SELECT 1"); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	_, err := c.Exec(e.ctx, "SELECT 1")
	if err == nil {
		t.Fatal("a third transaction ran although two stayed open")
	}
	if d := time.Since(start); d < time.Second || d > 5*time.Second {
		t.Fatalf("failed after %v, want about 1.5s: %v", d, err)
	}
	t.Logf("with two open for good the third failed after %v: %v", time.Since(start).Round(time.Millisecond), err)
	// The two that were open are not disturbed.
	for _, x := range []*pgx.Conn{a, b} {
		if _, err := x.Exec(e.ctx, "COMMIT"); err != nil {
			t.Fatal(err)
		}
	}
}

// Under load the limit holds: 40 clients on one tenant with a limit of 4 never
// have more than 4 transactions open, none fails, and afterwards exactly 4
// places are free (none leaked, none given twice).
func TestTenantMaxConnsUnderLoad(t *testing.T) {
	e := setup(t)
	const limit, clients = 4, 40
	e.addr = e.startProxy(t, func(o *proxy.Options) {
		o.TenantMaxConns = limit
		o.TenantMaxWait = 20 * time.Second
	})
	var most, txns atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan error, clients)
	stop := time.Now().Add(8 * time.Second)
	for range clients {
		c := e.client(t, pgx.QueryExecModeSimpleProtocol)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(stop) {
				var open int64
				// Other sessions with a transaction of this test open, plus this one.
				_, err := c.Exec(e.ctx, "BEGIN; SELECT pg_sleep(0.01) /*capload*/")
				if err == nil {
					err = c.QueryRow(e.ctx, "SELECT 1 + count(*) /*capload*/ FROM pg_stat_activity WHERE query LIKE '%capload%' AND state IN ('active', 'idle in transaction') AND pid <> pg_backend_pid()").Scan(&open)
				}
				if err == nil {
					_, err = c.Exec(e.ctx, "COMMIT")
				}
				if err != nil {
					errs <- err
					return
				}
				txns.Add(1)
				for {
					m := most.Load()
					if open <= m || most.CompareAndSwap(m, open) {
						break
					}
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("a transaction failed: %v", err)
	}
	t.Logf("%d clients, limit %d: %d transactions, at most %d open at once", clients, limit, txns.Load(), most.Load())
	if most.Load() > limit {
		t.Fatalf("%d transactions were open at once, the limit is %d", most.Load(), limit)
	}
	if most.Load() < limit || txns.Load() < 200 {
		t.Fatalf("the load did not reach the limit (%d open at most, %d transactions): the test proves nothing", most.Load(), txns.Load())
	}
	// Exactly limit places are free now.
	var held []*pgx.Conn
	for range limit {
		c := e.client(t, pgx.QueryExecModeSimpleProtocol)
		if _, err := c.Exec(e.ctx, "BEGIN; SELECT 1"); err != nil {
			t.Fatalf("a place was lost under load: %v", err)
		}
		held = append(held, c)
	}
	extra := e.client(t, pgx.QueryExecModeSimpleProtocol)
	done := make(chan error, 1)
	go func() { _, err := extra.Exec(e.ctx, "SELECT 1"); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("one transaction more than the limit ran after the load: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	for _, c := range held {
		if _, err := c.Exec(e.ctx, "COMMIT"); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
