//go:build proxy

package proxy_test

import (
	"fmt"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/pin/sqlite"
)

func exited(p *proc) <-chan error {
	ch := make(chan error, 1)
	go func() { ch <- p.cmd.Wait() }()
	return ch
}

// SIGTERM lets a transaction in flight finish, closes idle connections at once,
// refuses nothing it has already accepted, and leaves no record behind.
func TestShutdownFinishesTransactionsInFlight(t *testing.T) {
	e := setup(t)
	const addr, health = "127.0.0.1:16444", "127.0.0.1:16446"
	p := start(t, "proxy", "-store", e.path, "-blue", blueDSN, "-green", greenDSN, "-tenants", "acme,globex",
		"-listen", addr, "-lease-ttl", "5s", "-shutdown-timeout", "20s", "-metrics-listen", health)
	busy, idle := connectWhenUp(t, e, addr, "acme"), connectWhenUp(t, e, addr, "globex")
	if _, err := idle.Exec(e.ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	tx, err := busy.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(e.ctx, "INSERT INTO customers VALUES ('shutdown1', 'before') ON CONFLICT (tenant) DO UPDATE SET address = 'before'"); err != nil {
		t.Fatal(err)
	}
	probe := func(path string, want int) {
		t.Helper()
		r, err := http.Get("http://" + health + path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		r.Body.Close()
		if r.StatusCode != want {
			t.Fatalf("%s: status %d, want %d", path, r.StatusCode, want)
		}
	}
	probe("/healthz", 200)
	probe("/readyz", 200)
	done := exited(p)
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	p.waitLog(t, e.ctx, "shutting down")
	// Still alive, but a load balancer should send it nothing new.
	probe("/healthz", 200)
	probe("/readyz", 503)

	// The idle client is told to go; the proxy stays up for the open transaction.
	_, err = idle.Exec(e.ctx, "SELECT 1")
	if err == nil {
		t.Fatal("an idle connection survived shutdown")
	}
	t.Logf("idle client: %v", err)
	select {
	case err := <-done:
		t.Fatalf("the proxy exited with a transaction open: %v\n%s", err, p.log())
	case <-time.After(700 * time.Millisecond):
	}
	// The open transaction can still run and commit.
	if _, err := tx.Exec(e.ctx, "UPDATE customers SET address = 'after' WHERE tenant = 'shutdown1'"); err != nil {
		t.Fatalf("statement in the open transaction: %v", err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("exit after the transaction ended: %v\n%s", err, p.log())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the proxy did not exit after its last transaction:\n%s", p.log())
	}
	if got := e.scalar("blue", "SELECT address FROM customers WHERE tenant = 'shutdown1'"); got != "after" {
		t.Fatalf("the committed write is %q", got)
	}
	// Nothing is left in flight, so nothing needs reaping.
	s, err := sqlite.Open(e.ctx, e.path, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	snap, err := s.Snapshot(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, pn := range snap.Pins {
		if pn.InFlight != 0 {
			t.Fatalf("%s still has %d in flight", pn.Tenant, pn.InFlight)
		}
	}
	if !strings.Contains(p.log(), "stopped") {
		t.Fatalf("no clean stop logged:\n%s", p.log())
	}
	// And nobody can connect any more.
	if c, err := pgx.Connect(e.ctx, fmt.Sprintf("postgres://postgres@%s/acme?sslmode=disable", addr)); err == nil {
		c.Close(e.ctx)
		t.Fatal("connected to a proxy that has stopped")
	}
}

// A transaction that never ends cannot hold the proxy for ever.
func TestShutdownGivesUpOnATransactionThatNeverEnds(t *testing.T) {
	e := setup(t)
	const addr = "127.0.0.1:16445"
	p := start(t, "proxy", "-store", e.path, "-blue", blueDSN, "-green", greenDSN, "-tenants", "acme",
		"-listen", addr, "-lease-ttl", "5s", "-shutdown-timeout", "1s")
	c := connectWhenUp(t, e, addr, "acme")
	if _, err := c.Begin(e.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(e.ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	done := exited(p)
	start := time.Now()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("exit status 0 with a transaction still open:\n%s", p.log())
		}
		if d := time.Since(start); d < 900*time.Millisecond || d > 5*time.Second {
			t.Fatalf("gave up after %s, want about 1s", d)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("the proxy never exited:\n%s", p.log())
	}
	if !strings.Contains(p.log(), "exiting anyway") {
		t.Fatalf("no explanation logged:\n%s", p.log())
	}
}
