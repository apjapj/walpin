//go:build proxy

package proxy_test

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/proxy"
)

// A new walpin against the guard of 0.46.0, as during an upgrade before
// deploy/sql/guard.sql has been run again: walpin check warns and still
// passes, the proxy says so when it starts, and transactions work, each one
// calling walpin.enter.
func TestGuardOf046(t *testing.T) {
	bin := os.Getenv("WALPIN_BIN")
	if bin == "" {
		t.Skip("WALPIN_BIN not set: run through test/proxy/run.sh")
	}
	e := setup(t)
	install := func(file string, then ...string) {
		t.Helper()
		sql, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
			for _, s := range append([]string{string(sql)}, then...) {
				if _, err := e.pools[c].Exec(e.ctx, s, pgx.QueryExecModeSimpleProtocol); err != nil {
					t.Fatalf("%s on %s: %v", file, c, err)
				}
			}
		}
	}
	t.Cleanup(func() { install("../../deploy/sql/guard.sql") })
	// The old file puts back its own walpin.enter, which does not call
	// walpin.reenter; the old guard had no such function.
	install("testdata/guard-0.46.0.sql",
		"DROP FUNCTION walpin.reenter(text); DROP FUNCTION walpin.reenter(text, text, integer)")

	out, err := exec.Command(bin, "check", "-blue", blueDSN, "-green", greenDSN).CombinedOutput()
	if !strings.Contains(string(out), "the guard is older than 0.47.0") {
		t.Fatalf("walpin check does not name the old guard:\n%s", out)
	}
	if err != nil {
		t.Fatalf("walpin check failed on a guard the proxy works with: %v\n%s", err, out)
	}

	var mu sync.Mutex
	var logged []string
	e.addr = e.startProxy(t, func(o *proxy.Options) {
		o.Logf = func(format string, a ...any) {
			mu.Lock()
			logged = append(logged, fmt.Sprintf(format, a...))
			mu.Unlock()
		}
	})
	mu.Lock()
	said := strings.Join(logged, "\n")
	mu.Unlock()
	for _, c := range []string{"blue", "green"} {
		if !strings.Contains(said, "the guard on "+c+" has no walpin.reenter") {
			t.Errorf("the proxy did not say that the guard on %s is old; it logged:\n%s", c, said)
		}
	}

	c := e.client(t, pgx.QueryExecModeSimpleProtocol)
	const n = 20
	for i := 0; i < n; i++ {
		if _, err := c.Exec(e.ctx, "INSERT INTO customers VALUES ('acme', $1) ON CONFLICT (tenant) DO UPDATE SET address = excluded.address", fmt.Sprint(i)); err != nil {
			t.Fatalf("transaction %d with the old guard: %v", i, err)
		}
	}
	if got := e.scalar(pin.Blue, "SELECT address FROM customers WHERE tenant = 'acme'"); got != fmt.Sprint(n-1) {
		t.Fatalf("the last write is not on blue: address %q", got)
	}
}
