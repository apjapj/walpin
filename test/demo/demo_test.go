//go:build demo

package demo

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/release"
	"github.com/apjapj/walpin/internal/router"
)

// query runs one statement through psql inside the cluster's container, which
// keeps the demo free of third-party Go modules.
func query(ctx context.Context, c pin.Cluster, stmt string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", "compose", "-p", os.Getenv("WALPIN_PROJECT"),
		"-f", "../../deploy/compose/compose.yaml", "exec", "-T", string(c),
		"psql", "-U", "postgres", "-XqtA", "-v", "ON_ERROR_STOP=1", "-c", stmt)
	if os.Getenv("WALPIN_DIRECT") != "" {
		cmd = exec.CommandContext(ctx, "psql", "-h", string(c), "-U", "postgres",
			"-XqtA", "-v", "ON_ERROR_STOP=1", "-c", stmt)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s: %w: %s", c, err, stderr.String())
	}
	return strings.TrimSpace(string(out)), nil
}

type slots struct{}

func (slots) Confirmed(ctx context.Context, owner pin.Cluster) (pin.LSN, error) {
	s, err := query(ctx, owner, fmt.Sprintf(
		"SELECT confirmed_flush_lsn FROM pg_replication_slots WHERE slot_name = 'from_%s'", owner))
	if err != nil {
		return 0, err
	}
	return pin.ParseLSN(s)
}

func TestTenantMoveDuringLagSpike(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	must := func(s string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	const read = "SELECT address FROM customers WHERE tenant = 'acme'"
	const oldAddr, newAddr = "1 Old Street", "2 New Road"
	store := pin.NewMemory(0, nil)
	begin := func(percent int) (pin.Cluster, pin.Token) {
		owner, tx, err := store.Begin(ctx, "acme", router.Preferred("demo", "acme", percent))
		if err != nil {
			t.Fatal(err)
		}
		return owner, tx
	}
	releaseOnce := func() int {
		t.Helper()
		n, err := release.Once(ctx, store, slots{})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	readPinned := func() (pin.Cluster, string) {
		t.Helper()
		owner, tx := begin(100)
		got := must(query(ctx, owner, read))
		if err := store.CompleteRead(ctx, "acme", tx); err != nil {
			t.Fatal(err)
		}
		return owner, got
	}

	must(query(ctx, pin.Green, "ALTER SUBSCRIPTION from_blue DISABLE"))
	for must(query(ctx, pin.Blue, "SELECT active FROM pg_replication_slots WHERE slot_name = 'from_blue'")) != "f" {
		time.Sleep(200 * time.Millisecond)
	}
	t.Log("replication blue -> green is paused (simulated lag spike)")

	owner, tx := begin(0)
	must(query(ctx, owner, "UPDATE customers SET address = '"+newAddr+"' WHERE tenant = 'acme'"))
	lsn, err := pin.ParseLSN(must(query(ctx, owner, "SELECT pg_current_wal_lsn()")))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Complete(ctx, "acme", tx, lsn); err != nil {
		t.Fatal(err)
	}
	t.Logf("customer saves %q on %s; ramp then moves to 100%% green", newAddr, owner)

	const ttl = 2 * time.Second
	time.Sleep(ttl + time.Second)
	naive := must(query(ctx, router.Preferred("demo", "acme", 100), read))
	if naive != oldAddr {
		t.Fatalf("expected a stale read without a pin, got %q", naive)
	}
	t.Logf("without walpin (ramp only, or a %s TTL that has expired): green returns %q  <- STALE", ttl, naive)

	if n := releaseOnce(); n != 0 {
		t.Fatalf("released %d pins while replication was paused", n)
	}
	owner, got := readPinned()
	if owner != pin.Blue || got != newAddr {
		t.Fatalf("pinned read: %s %q", owner, got)
	}
	t.Logf("with walpin: pin held, %s returns %q", owner, got)

	must(query(ctx, pin.Green, "ALTER SUBSCRIPTION from_blue ENABLE"))
	for releaseOnce() == 0 {
		time.Sleep(200 * time.Millisecond)
	}
	owner, got = readPinned()
	if owner != pin.Green || got != newAddr {
		t.Fatalf("after release: %s %q", owner, got)
	}
	t.Logf("replication resumed: pin released, %s returns %q", owner, got)
}
