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

// hinted reads the table on the cluster directly. With data checksums (the
// default from PostgreSQL 18) the first read of a row version after a
// checkpoint writes one WAL record, a page image for the hint it sets, and the
// proxy then counts that read as a write: the safe side, but not what these
// tests ask about. Read once here, a row has its hints and a read through the
// proxy writes nothing.
func (e *env) hinted(t *testing.T) {
	t.Helper()
	if _, err := e.pools[pin.Blue].Exec(e.ctx, "SELECT count(*) FROM customers"); err != nil {
		t.Fatal(err)
	}
}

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
	e.hinted(t)
	for i := 0; i < 3; i++ { // the first answer on a connection was "unknown" before 0.48.0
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
	e.hinted(t)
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

// A tenant that only reads is not taken for a writer because it is handed a
// server connection on which another tenant's transaction was assumed to be a
// write: the count kept on that connection is forgotten, not compared.
func TestWriteWindowOfAnotherTenant(t *testing.T) {
	e := setup(t)
	var v int
	if err := e.pools[pin.Blue].QueryRow(e.ctx, "SELECT current_setting('server_version_num')::int").Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v < 180000 {
		t.Skip("the proxy tells reads from writes on PostgreSQL 18 and later only")
	}
	addr := e.startProxy(t, func(o *proxy.Options) {
		o.WriteWindow = time.Minute
		o.Tenants = []string{"acme", "globex"}
		o.MaxConns = 1 // both tenants use the same server connection
	})
	p := e.last
	conn := func(tenant string) func(string) {
		c, err := pgx.Connect(e.ctx, fmt.Sprintf("postgres://postgres@%s/%s?sslmode=disable", addr, tenant))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close(e.ctx) })
		return func(sql string) {
			t.Helper()
			if _, err := c.Exec(e.ctx, sql); err != nil {
				t.Fatalf("%s: %s: %v", tenant, sql, err)
			}
			e.quiet(t)
		}
	}
	count := func(kind string) int {
		var m strings.Builder
		p.WriteMetrics(&m)
		key := fmt.Sprintf(`walpin_proxy_transactions_total{cluster="blue",kind=%q} `, kind)
		_, rest, ok := strings.Cut(m.String(), key)
		if !ok {
			t.Fatalf("no %s in the metrics", key)
		}
		n := 0
		fmt.Sscanf(rest, "%d", &n)
		return n
	}
	acme, globex := conn("acme"), conn("globex")
	e.hinted(t)
	for i := 0; i < 2; i++ { // the first answer on a connection was "unknown" before 0.48.0
		acme("SELECT count(*) FROM customers")
	}
	acme("INSERT INTO customers VALUES ('other', 'x') ON CONFLICT (tenant) DO UPDATE SET address = 'x'") // measured: acme's window opens
	acme("UPDATE customers SET address = 'y' WHERE tenant = 'other'")                                    // assumed, and it writes
	if n := count("assumed"); n != 1 {
		t.Fatalf("%d transactions assumed to write after acme's second write, want 1", n)
	}
	e.hinted(t)
	writes, reads := count("write"), count("read")
	globex("SELECT count(*) FROM customers") // on the connection acme just wrote through
	globex("SELECT count(*) FROM customers")
	globex("SELECT count(*) FROM customers")
	if w, a, r := count("write")-writes, count("assumed")-1, count("read")-reads; w != 0 || a != 0 || r < 2 {
		t.Fatalf("globex only read, after acme wrote on the same connection: %d counted as measured writes, %d as assumed, %d as reads; want 0, 0 and at least 2", w, a, r)
	}
	acme("DELETE FROM customers WHERE tenant = 'other'")
}
