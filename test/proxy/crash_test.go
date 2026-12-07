//go:build proxy

package proxy_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/runner"
)

const advisory = "SELECT count(*)::text FROM pg_locks WHERE locktype = 'advisory' AND classid = 2002873456 AND mode = 'ShareLock' AND granted"

// A proxy process is killed while a client transaction is running through it.
// The cluster must keep treating the holder as live until that transaction is
// gone, and only then may the reaper clear the record.
func TestKilledProxyIsReapedOnlyAfterItsTransactionEnds(t *testing.T) {
	bin := os.Getenv("WALPIN_BIN")
	if bin == "" {
		t.Skip("WALPIN_BIN not set: run through test/proxy/run.sh")
	}
	e := setup(t)
	const addr = "127.0.0.1:16432"
	cmd := exec.Command(bin, "proxy", "-store", e.path, "-blue", blueDSN, "-green", greenDSN,
		"-tenants", "acme", "-listen", addr, "-lease-ttl", "1s")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	kill := func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); cmd.Wait() }
	defer kill()

	var c *pgx.Conn
	for {
		var err error
		c, err = pgx.Connect(e.ctx, fmt.Sprintf("postgres://postgres@%s/acme?sslmode=disable", addr))
		if err == nil {
			break
		}
		if e.ctx.Err() != nil {
			t.Fatalf("proxy never accepted: %v\n%s", err, out.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, err := c.Exec(e.ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	if got := e.scalar(pin.Blue, advisory); got != "0" {
		t.Fatalf("an idle proxy still holds %s guard locks", got)
	}

	// A transaction that is still running when the proxy dies.
	tx, err := c.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(e.ctx, "INSERT INTO customers VALUES ('crash', 'x')"); err != nil {
		t.Fatal(err)
	}
	go c.Exec(context.Background(), "SELECT pg_sleep(4)") // runs inside tx, blocks
	for e.scalar(pin.Blue, advisory) != "1" {
		if e.ctx.Err() != nil {
			t.Fatal("running transaction never held the guard")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// The guard is taken at BEGIN, so wait until the statement is really running:
	// a backend that is merely idle in a transaction notices a dead client at once
	// and rolls back, which would make the reaper right to proceed.
	for e.scalar(pin.Blue, "SELECT count(*)::text FROM pg_stat_activity WHERE state = 'active' AND query LIKE 'SELECT pg_sleep(4)%'") != "1" {
		if e.ctx.Err() != nil {
			t.Fatal("the long statement never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Log("transaction running: the cluster sees one guarded connection")
	kill()
	t.Log("proxy killed")

	// A separate fencer with a short lock timeout, as the runner would have.
	pass := func() runner.Result {
		return runner.Pass(e.ctx, runner.Config{Store: e.store, Positions: e.c, Fencer: e.c})
	}
	time.Sleep(1200 * time.Millisecond) // the lease runs out
	r := pass()
	if r.Reaped != 0 || r.Err == nil || !strings.Contains(r.Err.Error(), "lock timeout") {
		t.Fatalf("reaped %d while the transaction was still running: %v", r.Reaped, r.Err)
	}
	t.Log("lease expired but the transaction runs on: fence waits, record kept")

	for r.Reaped == 0 {
		if e.ctx.Err() != nil {
			t.Fatalf("never reaped: %v", r.Err)
		}
		time.Sleep(300 * time.Millisecond)
		r = pass()
	}
	if got := e.scalar(pin.Blue, advisory); got != "0" {
		t.Fatalf("guard locks remain after the backend ended: %s", got)
	}
	if got := e.scalar(pin.Blue, "SELECT count(*)::text FROM customers WHERE tenant = 'crash'"); got != "0" {
		t.Fatalf("a transaction that was never committed is visible: %s", got)
	}
	holder := e.scalar(pin.Blue, "SELECT id FROM walpin.holders WHERE fenced")
	if _, err := e.pools[pin.Blue].Exec(e.ctx, "SELECT walpin.enter($1)", holder); err == nil {
		t.Fatal("the dead holder can still enter")
	}
	t.Log("transaction gone: reaped, holder fenced on the cluster")
}
