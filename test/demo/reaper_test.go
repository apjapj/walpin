//go:build demo

package demo

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/pin/sqlite"
	"github.com/apjapj/walpin/internal/reap"
	"github.com/apjapj/walpin/internal/release"
)

const (
	crashEnv = "WALPIN_CRASH_STORE"
	leaseTTL = time.Second
)

type fencer struct{}

func (fencer) Fence(ctx context.Context, c pin.Cluster, h pin.HolderID) (pin.LSN, error) {
	// Two statements: the lock timeout, then the fence in its own transaction.
	if _, err := query(ctx, c, fmt.Sprintf("BEGIN; SET LOCAL lock_timeout = '500ms'; SELECT walpin.fence('%s'); COMMIT", h)); err != nil {
		return 0, err
	}
	s, err := query(ctx, c, "SELECT pg_current_wal_lsn()")
	if err != nil {
		return 0, err
	}
	return pin.ParseLSN(s)
}

func insert(h pin.HolderID, key string, sleep int) string {
	return fmt.Sprintf("BEGIN; SELECT walpin.guard('%s'); INSERT INTO customers VALUES ('%s', 'x'); "+
		"SELECT pg_sleep(%d); COMMIT", h, key, sleep)
}

// crash is the doomed proxy. It starts a slow transaction and waits to be
// killed while that transaction is still running on blue.
func crash(t *testing.T, path string) {
	ctx := context.Background()
	s, err := sqlite.Open(ctx, path, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
		if _, err := query(ctx, c, fmt.Sprintf("SELECT walpin.register('%s')", s.Holder())); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Heartbeat(ctx, leaseTTL); err != nil {
		t.Fatal(err)
	}
	owner, _, err := s.Begin(ctx, "crash", pin.Blue)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".holder", []byte(s.Holder()), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = query(ctx, owner, insert(s.Holder(), "crash-1", 6))
	t.Fatalf("not killed: %v", err)
}

// A proxy is killed while its transaction is still running. The reaper must not
// clear the record until that transaction has ended, and the committed row must
// reach green before the tenant may move.
func TestReaperAfterCrash(t *testing.T) {
	if path := os.Getenv(crashEnv); path != "" {
		crash(t, path)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	must := func(s string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	schema, err := os.ReadFile("../../deploy/sql/guard.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
		must(query(ctx, c, string(schema)))
	}
	path := filepath.Join(t.TempDir(), "pins.db")
	if err := sqlite.Init(ctx, path); err != nil {
		t.Fatal(err)
	}

	proxy := exec.Command(os.Args[0], "-test.run=^TestReaperAfterCrash$")
	proxy.Env = append(os.Environ(), crashEnv+"="+path)
	proxy.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out strings.Builder
	proxy.Stdout, proxy.Stderr = &out, &out
	if err := proxy.Start(); err != nil {
		t.Fatal(err)
	}
	kill := func() { syscall.Kill(-proxy.Process.Pid, syscall.SIGKILL); proxy.Wait() }
	defer kill()
	const running = "SELECT count(*) FROM pg_stat_activity WHERE pid <> pg_backend_pid() AND query LIKE '%crash-1%' AND wait_event = 'PgSleep'"
	for must(query(ctx, pin.Blue, running)) != "1" {
		if ctx.Err() != nil {
			t.Fatalf("transaction never started: %s", out.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
	holder := pin.HolderID(must(func() (string, error) { b, err := os.ReadFile(path + ".holder"); return string(b), err }()))
	kill()
	t.Log("proxy killed while its transaction is still running on blue")

	s, err := sqlite.Open(ctx, path, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n, err := release.Once(ctx, s, slots{}); n != 0 || err != nil {
		t.Fatalf("released %d, %v", n, err)
	}
	time.Sleep(leaseTTL)
	n, err := reap.Once(ctx, s, fencer{})
	if n != 0 || err == nil || !strings.Contains(err.Error(), "lock timeout") {
		t.Fatalf("reaped %d while the transaction ran: %v", n, err)
	}
	t.Log("lease expired: fence waits on the running transaction, record kept")

	for n == 0 {
		if ctx.Err() != nil {
			t.Fatalf("never reaped: %v", err)
		}
		n, err = reap.Once(ctx, s, fencer{})
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Log("transaction ended: holder fenced on both clusters, record cleared")

	for {
		released, err := release.Once(ctx, s, slots{})
		if err != nil {
			t.Fatal(err)
		}
		if released == 1 {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("pin never released")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got := must(query(ctx, pin.Green, "SELECT count(*) FROM customers WHERE tenant = 'crash-1'")); got != "1" {
		t.Fatalf("pin released but green has %s rows", got)
	}
	t.Log("pin released, and the dead proxy's committed row is on green")

	_, err = query(ctx, pin.Blue, insert(holder, "crash-2", 0))
	if err == nil || !strings.Contains(err.Error(), "fenced or not registered") {
		t.Fatalf("dead holder wrote again: %v", err)
	}
	t.Log("a late transaction from the dead holder is refused by the database")
}
