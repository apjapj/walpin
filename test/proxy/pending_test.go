//go:build proxy

package proxy_test

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/proxy"
)

// A login beyond -max-pending-logins gets an error message, and the proxy
// counts it. A client already logged in does not use up the limit.
func TestPendingLoginsRefusedWithMessage(t *testing.T) {
	e := setup(t)
	addr := e.startProxy(t, func(o *proxy.Options) { o.MaxPendingLogins = 1 })
	p := e.last
	dsn := fmt.Sprintf("postgres://postgres@%s/acme?sslmode=disable", addr)
	first, err := pgx.Connect(e.ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close(e.ctx)
	// A connection that says nothing stays "logging in" until the startup timeout.
	idle, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	time.Sleep(200 * time.Millisecond)
	_, err = pgx.Connect(e.ctx, dsn)
	if err == nil || !strings.Contains(err.Error(), "too many connections are logging in") || !strings.Contains(err.Error(), "53300") {
		t.Fatalf("login beyond the limit: got %v, want the refusal message", err)
	}
	var m strings.Builder
	p.WriteMetrics(&m)
	if !strings.Contains(m.String(), "walpin_proxy_pending_refused_logins_total 1\n") {
		t.Fatalf("refusal not counted:\n%s", m.String())
	}
	idle.Close()
	var c *pgx.Conn
	for i := 0; i < 50; i++ {
		if c, err = pgx.Connect(e.ctx, dsn); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("login after the idle connection left: %v", err)
	}
	c.Close(e.ctx)
	if _, err := first.Exec(e.ctx, "SELECT 1"); err != nil {
		t.Fatalf("the first client: %v", err)
	}
}
