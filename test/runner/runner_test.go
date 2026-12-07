//go:build runner

package runner_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/apjapj/walpin/internal/pg"
	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/pin/sqlite"
	"github.com/apjapj/walpin/internal/runner"
)

const (
	blueDSN  = "host=blue user=postgres dbname=postgres"
	greenDSN = "host=green user=postgres dbname=postgres"
)

type env struct {
	t     *testing.T
	ctx   context.Context
	pools map[pin.Cluster]*pgxpool.Pool
	c     *pg.Clusters
	path  string
}

func setup(t *testing.T) *env {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	e := &env{t: t, ctx: ctx, pools: map[pin.Cluster]*pgxpool.Pool{}}
	for cl, dsn := range map[pin.Cluster]string{pin.Blue: blueDSN, pin.Green: greenDSN} {
		p, err := pgxpool.New(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		e.pools[cl] = p
	}
	c, err := pg.Open(ctx, pg.Config{BlueDSN: blueDSN, GreenDSN: greenDSN, LockTimeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	e.c = c
	e.path = filepath.Join(t.TempDir(), "pins.db")
	if err := sqlite.Init(ctx, e.path); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) open() *sqlite.Store {
	e.t.Helper()
	s, err := sqlite.Open(e.ctx, e.path, 0, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { s.Close() })
	return s
}

func (e *env) exec(c pin.Cluster, sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pools[c].Exec(e.ctx, sql, args...); err != nil {
		e.t.Fatalf("%s: %v", c, err)
	}
}

func (e *env) scalar(c pin.Cluster, sql string, args ...any) string {
	e.t.Helper()
	var s string
	if err := e.pools[c].QueryRow(e.ctx, sql, args...).Scan(&s); err != nil {
		e.t.Fatalf("%s: %v", c, err)
	}
	return s
}

// start runs the runner until the test ends.
func (e *env) start(s pin.Store) {
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runner.Run(ctx, runner.Config{Store: s, Positions: e.c, Fencer: e.c, Interval: 100 * time.Millisecond, Logf: e.t.Logf})
	}()
	e.t.Cleanup(func() { cancel(); <-done })
}

// writeAndPin writes on blue under a pin and records the end position.
func (e *env) writeAndPin(s pin.Store, tenant, addr string) {
	e.t.Helper()
	owner, tx, err := s.Begin(e.ctx, tenant, pin.Blue)
	if err != nil || owner != pin.Blue {
		e.t.Fatalf("begin: %v %v", owner, err)
	}
	e.exec(owner, "INSERT INTO customers VALUES ($1, $2) ON CONFLICT (tenant) DO UPDATE SET address = $2", tenant, addr)
	lsn, err := pin.ParseLSN(e.scalar(owner, "SELECT pg_current_wal_lsn()::text"))
	if err != nil {
		e.t.Fatal(err)
	}
	if err := s.Complete(e.ctx, tenant, tx, lsn); err != nil {
		e.t.Fatal(err)
	}
}

// where asks where a read for green would go now, without leaving a record.
func (e *env) where(s pin.Store, tenant string) pin.Cluster {
	e.t.Helper()
	owner, tx, err := s.Begin(e.ctx, tenant, pin.Green)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := s.CompleteRead(e.ctx, tenant, tx); err != nil {
		e.t.Fatal(err)
	}
	return owner
}

func (e *env) waitFor(what string, ok func() bool) {
	e.t.Helper()
	for !ok() {
		if e.ctx.Err() != nil {
			e.t.Fatalf("timed out: %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The pin must outlast a stalled replication stream and go only once the row
// has reached green.
func TestReleaseWaitsForReplication(t *testing.T) {
	e := setup(t)
	s := e.open()
	e.exec(pin.Green, "ALTER SUBSCRIPTION from_blue DISABLE")
	e.waitFor("slot to go idle", func() bool {
		return e.scalar(pin.Blue, "SELECT active::text FROM pg_replication_slots WHERE slot_name = 'from_blue'") == "false"
	})
	e.writeAndPin(s, "acme", "2 New Road")
	e.start(s)

	time.Sleep(1500 * time.Millisecond)
	if got := e.where(s, "acme"); got != pin.Blue {
		t.Fatalf("pin released to %s while replication was stalled", got)
	}
	t.Log("replication stalled: still pinned to blue")

	e.exec(pin.Green, "ALTER SUBSCRIPTION from_blue ENABLE")
	e.waitFor("release", func() bool { return e.where(s, "acme") == pin.Green })
	if got := e.scalar(pin.Green, "SELECT address FROM customers WHERE tenant = 'acme'"); got != "2 New Road" {
		t.Fatalf("released before the row reached green: %q", got)
	}
	t.Log("replication resumed: released, and green has the row")
}

// A proxy dies with a transaction running. Its records stay while that
// transaction runs, then go, the pin is released after replication, and the
// dead proxy is refused.
func TestReapsDeadProxy(t *testing.T) {
	e := setup(t)
	dead := e.open()
	if err := e.c.Register(e.ctx, dead.Holder()); err != nil {
		t.Fatal(err)
	}
	if err := dead.Heartbeat(e.ctx, 500*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	owner, _, err := dead.Begin(e.ctx, "crash", pin.Blue)
	if err != nil {
		t.Fatal(err)
	}
	// The proxy's transaction is running on blue and its record is never
	// completed, as if the proxy had been killed mid-flight.
	tx, err := e.pools[owner].Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(e.ctx, "SELECT walpin.guard($1)", string(dead.Holder())); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(e.ctx, "INSERT INTO customers VALUES ('crash', 'x')"); err != nil {
		t.Fatal(err)
	}

	live := e.open()
	e.start(live)
	time.Sleep(1500 * time.Millisecond) // lease expired; the fence is blocked by tx
	if got := e.where(live, "crash"); got != pin.Blue {
		t.Fatalf("pin released while a transaction was running: %s", got)
	}
	t.Log("lease expired, transaction still running: record kept")

	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.waitFor("release after reap", func() bool { return e.where(live, "crash") == pin.Green })
	if got := e.scalar(pin.Green, "SELECT count(*)::text FROM customers WHERE tenant = 'crash'"); got != "1" {
		t.Fatal("released before the committed row reached green")
	}
	if _, _, err := dead.Begin(e.ctx, "other", pin.Blue); !errors.Is(err, pin.ErrFenced) {
		t.Fatalf("dead proxy not refused by the pin store: %v", err)
	}
	if _, err := e.pools[pin.Blue].Exec(e.ctx, "SELECT walpin.guard($1)", string(dead.Holder())); err == nil {
		t.Fatal("dead proxy not refused by the database")
	}
	t.Log("reaped after commit, released after replication, dead proxy refused")
}
