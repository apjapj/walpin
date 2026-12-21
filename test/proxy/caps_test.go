//go:build proxy

package proxy_test

import (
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
