//go:build proxy

package proxy_test

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/proxy"
)

// A client is answered before its server connection is back in the pool. One
// that sends its next statement at once must still be given that connection,
// not a second one: the first transaction on a server connection has no
// earlier count of WAL records and is counted as a write.
func TestSessionKeepsToOneServerConnection(t *testing.T) {
	e := setup(t)
	backends := func() int {
		n, err := strconv.Atoi(e.scalar("blue", "SELECT count(*)::text FROM pg_stat_activity WHERE backend_type = 'client backend'"))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	c := e.client(t, pgx.QueryExecModeSimpleProtocol)
	if _, err := c.Exec(e.ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	before := backends()
	const n = 300
	for range n {
		if _, err := c.Exec(e.ctx, "SELECT 1"); err != nil {
			t.Fatal(err)
		}
	}
	// More, not other: a connection that an earlier test left may close meanwhile.
	if after := backends(); after > before {
		t.Errorf("client backends on blue: %d before %d statements of one client, %d after", before, n, after)
	}
	e.quiet(t)
	// Before PostgreSQL 18 the proxy cannot tell reads from writes, so every
	// transaction is counted as "unknown" there.
	var v int
	if err := e.pools[pin.Blue].QueryRow(e.ctx, "SELECT current_setting('server_version_num')::int").Scan(&v); err != nil {
		t.Fatal(err)
	}
	var m strings.Builder
	e.last.WriteMetrics(&m)
	for _, line := range regexp.MustCompile(`(?m)^walpin_proxy_(transactions_total\{cluster="blue",kind="unknown"\}|return_wait_timeouts_total) .*$`).FindAllString(m.String(), -1) {
		t.Log(line)
		f := strings.Fields(line)
		got, _ := strconv.Atoi(f[len(f)-1])
		if strings.Contains(line, "unknown") && got > 1 && v >= 180000 || strings.Contains(line, "timeouts") && got > 0 {
			t.Errorf("%s: want at most one unknown transaction and no timeout", line)
		}
	}
}

// On PostgreSQL 18 and later no transaction is "unknown": on a connection with
// no count kept (its first use, or after a transaction assumed to write) the
// count is read as the transaction starts.
func TestNoUnknownTransactions(t *testing.T) {
	e := setup(t)
	var v int
	if err := e.pools[pin.Blue].QueryRow(e.ctx, "SELECT current_setting('server_version_num')::int").Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v < 180000 {
		t.Skip("the proxy tells reads from writes on PostgreSQL 18 and later only")
	}
	const window = 500 * time.Millisecond
	addr := e.startProxy(t, func(o *proxy.Options) { o.WriteWindow = window })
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
	count := func(kind string) int {
		var m strings.Builder
		e.last.WriteMetrics(&m)
		f := regexp.MustCompile(`cluster="blue",kind="` + kind + `"\} (\d+)`).FindStringSubmatch(m.String())
		if f == nil {
			t.Fatalf("no count of %s transactions", kind)
		}
		n, _ := strconv.Atoi(f[1])
		return n
	}
	exec("SELECT count(*) FROM customers") // the connection's first use
	if r, u := count("read"), count("unknown"); r != 1 || u != 0 {
		t.Fatalf("the first transaction on a connection: %d read, %d unknown; want 1 and 0", r, u)
	}
	exec("INSERT INTO customers VALUES ('known', 'x') ON CONFLICT (tenant) DO UPDATE SET address = 'x'")
	exec("SELECT count(*) FROM customers") // inside the window: assumed, and the count is forgotten
	if w, a := count("write"), count("assumed"); w != 1 || a != 1 {
		t.Fatalf("a write and a read inside its window: %d write, %d assumed; want 1 and 1", w, a)
	}
	time.Sleep(window + 200*time.Millisecond)
	exec("SELECT count(*) FROM customers") // the first one asked about after the window
	if r, u := count("read"), count("unknown"); r != 2 || u != 0 {
		t.Fatalf("the first transaction after the window: %d read, %d unknown; want 2 and 0", r, u)
	}
	exec("DELETE FROM customers WHERE tenant = 'known'")
}
