//go:build proxy

package proxy_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/proxy"
)

// With a write window, a read that follows a measured write of the tenant is
// counted as a write without asking the cluster; once the window is over a
// read is a read again.
func TestWriteWindow(t *testing.T) {
	e := setup(t)
	var v int
	if err := e.pools[pin.Blue].QueryRow(e.ctx, "SELECT current_setting('server_version_num')::int").Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v < 180000 {
		t.Skip("the proxy tells reads from writes on PostgreSQL 18 and later only")
	}
	const window = 1500 * time.Millisecond
	addr := e.startProxy(t, func(o *proxy.Options) { o.WriteWindow = window })
	p := e.last
	c, err := pgx.Connect(e.ctx, fmt.Sprintf("postgres://postgres@%s/acme?sslmode=disable", addr))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(e.ctx)
	exec := func(sql string) {
		t.Helper()
		if _, err := c.Exec(e.ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		e.quiet(t)
	}
	clear := func() {
		if _, err := e.store.Release(e.ctx, pin.Blue, ^pin.LSN(0)>>1); err != nil {
			t.Fatal(err)
		}
	}
	assumed := func() bool {
		var m strings.Builder
		p.WriteMetrics(&m)
		return strings.Contains(m.String(), `cluster="blue",kind="assumed"} 1`)
	}
	for i := 0; i < 3; i++ { // the first answer on a connection is "unknown"
		exec("SELECT count(*) FROM customers")
	}
	clear()
	exec("INSERT INTO customers VALUES ('window', 'x') ON CONFLICT (tenant) DO UPDATE SET address = 'x'")
	clear()
	if assumed() {
		t.Fatal("a measured write was counted as assumed")
	}
	exec("SELECT count(*) FROM customers")
	if released(t, e) || !assumed() {
		t.Fatalf("a read inside the window: pin released %v, counted as assumed %v; want a pin and one assumed", released(t, e), assumed())
	}
	clear()
	time.Sleep(window + 200*time.Millisecond)
	// The first transaction asked about after the window may still look like a
	// write (the kept count is from before the read above); the next is a read.
	exec("SELECT count(*) FROM customers")
	clear()
	exec("SELECT count(*) FROM customers")
	if !released(t, e) {
		t.Fatal("a read after the window extended the pin")
	}
	exec("DELETE FROM customers WHERE tenant = 'window'")
}
