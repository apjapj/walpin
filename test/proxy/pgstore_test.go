//go:build proxy

package proxy_test

import (
	"crypto/rand"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
)

// Two proxy processes, as on two hosts, share a PostgreSQL pin store. A pin made
// through one holds for the other; with the store gone, neither runs anything.
func TestSharedPostgresStore(t *testing.T) {
	bin, base := os.Getenv("WALPIN_BIN"), os.Getenv("WALPIN_TEST_STORE_DSN")
	if bin == "" || base == "" {
		t.Skip("WALPIN_BIN or WALPIN_TEST_STORE_DSN not set: run through test/proxy/run.sh")
	}
	e := setup(t)
	admin := func(sql string) {
		t.Helper()
		if out, err := exec.Command("psql", base, "-XqtA", "-v", "ON_ERROR_STOP=1", "-c", sql).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", sql, err, out)
		}
	}
	db := "proxy_" + strings.ToLower(rand.Text())
	admin("CREATE DATABASE " + db)
	t.Cleanup(func() { admin("DROP DATABASE " + db + " WITH (FORCE)") })
	// Through the environment, as a password would be.
	t.Setenv("WALPIN_STORE_DSN", base+" dbname="+db)
	walpin := func(args ...string) string {
		t.Helper()
		out, err := exec.Command(bin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("walpin %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	walpin("init")

	const first, second = "127.0.0.1:16446", "127.0.0.1:16447"
	common := []string{"-blue", blueDSN, "-green", greenDSN, "-tenants", "acme"}
	start(t, append([]string{"proxy", "-listen", first, "-percent", "0"}, common...)...)
	start(t, append([]string{"proxy", "-listen", second, "-percent", "100"}, common...)...)
	a := connectWhenUp(t, e, first, "acme")
	b := connectWhenUp(t, e, second, "acme")

	// Replication blue -> green stalls, so the write cannot be confirmed.
	if _, err := e.pools["green"].Exec(e.ctx, "ALTER SUBSCRIPTION from_blue DISABLE"); err != nil {
		t.Fatal(err)
	}
	defer e.pools["green"].Exec(e.ctx, "ALTER SUBSCRIPTION from_blue ENABLE")
	if _, err := a.Exec(e.ctx, "INSERT INTO customers VALUES ('pgstore', 'x')"); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := b.QueryRow(e.ctx, "SELECT address FROM customers WHERE tenant = 'pgstore'").Scan(&got); err != nil || got != "x" {
		t.Fatalf("the other proxy did not follow the pin: %q, %v", got, err)
	}
	if s := walpin("status"); !strings.Contains(s, "acme") || !strings.Contains(s, "blue") {
		t.Fatalf("status:\n%s", s)
	}
	if s := walpin("status", "-blue", blueDSN, "-green", greenDSN); !strings.Contains(s, "Pin store: system ") || !strings.Contains(s, "blue: ") {
		t.Fatalf("status without the store's record:\n%s", s)
	}
	run := append([]string{"run", "-once"}, "-blue", blueDSN, "-green", greenDSN)
	if s := walpin(run...); !strings.Contains(s, "released 0 pins") {
		t.Fatalf("released before replication caught up:\n%s", s)
	}
	if _, err := e.pools["green"].Exec(e.ctx, "ALTER SUBSCRIPTION from_blue ENABLE"); err != nil {
		t.Fatal(err)
	}
	for !strings.Contains(walpin(run...), "released 1 pins") {
		if e.ctx.Err() != nil {
			t.Fatal("never released")
		}
		time.Sleep(200 * time.Millisecond)
	}

	// The store goes away while a transaction is open. It still commits on the
	// cluster; the proxy records its end once the store is back, without a restart.
	open, err := a.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := open.Exec(e.ctx, "INSERT INTO customers VALUES ('during', 'x')"); err != nil {
		t.Fatal(err)
	}
	admin("ALTER DATABASE " + db + " ALLOW_CONNECTIONS false")
	admin("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '" + db + "'")
	if err := open.Commit(e.ctx); err != nil {
		t.Fatalf("commit during the outage: %v", err)
	}
	admin("ALTER DATABASE " + db + " ALLOW_CONNECTIONS true")
	for !strings.Contains(walpin(run...), "released 1 pins") {
		if e.ctx.Err() != nil {
			t.Fatalf("the transaction was never recorded:\n%s", walpin("status"))
		}
		time.Sleep(200 * time.Millisecond)
	}

	// The store goes away again.
	admin("ALTER DATABASE " + db + " ALLOW_CONNECTIONS false")
	admin("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '" + db + "'")
	if _, err := a.Exec(e.ctx, "INSERT INTO customers VALUES ('outage', 'x')"); err == nil {
		t.Fatal("a transaction ran without the pin store")
	}
	for _, c := range []string{"blue", "green"} {
		if n := e.scalar(pin.Cluster(c), "SELECT count(*)::text FROM customers WHERE tenant = 'outage'"); n != "0" {
			t.Fatalf("the refused write reached %s", c)
		}
	}
	admin("ALTER DATABASE " + db + " ALLOW_CONNECTIONS true")
}
