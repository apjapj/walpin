package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/apjapj/walpin/internal/pin"
)

// schemaV1 is the schema of walpin 0.26 to 0.43, kept to test the upgrade.
const schemaV1 = `
CREATE SCHEMA walpin_store;
CREATE TABLE walpin_store.meta (version integer NOT NULL);
CREATE TABLE walpin_store.pins (
	tenant      text PRIMARY KEY,
	owner       text NOT NULL CHECK (owner IN ('blue', 'green')),
	lsn         bigint NOT NULL DEFAULT 0,
	last_write  bigint NOT NULL DEFAULT 0,
	drain_id    bigint NOT NULL DEFAULT 0,
	drain_until bigint NOT NULL DEFAULT 0
);
CREATE TABLE walpin_store.txns (
	id      bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	tenant  text NOT NULL REFERENCES walpin_store.pins (tenant),
	holder  text NOT NULL,
	started bigint NOT NULL
);
CREATE INDEX txns_tenant ON walpin_store.txns (tenant);
CREATE INDEX txns_holder ON walpin_store.txns (holder);
CREATE TABLE walpin_store.holders (
	id        text PRIMARY KEY,
	until     bigint NOT NULL,
	condemned boolean NOT NULL DEFAULT false,
	reaped    boolean NOT NULL DEFAULT false
);
`

// While a transaction is in flight its pin is there: a Release that may drop
// every idle pin runs all the time, and after each Begin the pin is looked for
// before the Complete. With the locks taken inside the Begin statement instead
// of before it, this fails within a second.
func TestPinStaysUnderATransaction(t *testing.T) {
	for name, opts := range map[string][]Option{
		"batched": nil,
		"direct":  {WithCompleteFlushers(0), WithBeginFlushers(0)},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dsn := newStore(t)
			s, err := Open(ctx, dsn, 0, nil, opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			runner := mustOpen(t, dsn, 0, nil)
			look, err := pgx.Connect(ctx, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer look.Close(ctx)
			var lookMu sync.Mutex
			stop := make(chan struct{})
			var wg sync.WaitGroup
			var begun, lost, released atomic.Int64
			fail := make(chan error, 1)
			report := func(err error) {
				select {
				case fail <- err:
				default:
				}
			}
			for w := range 24 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := 0; ; i++ {
						select {
						case <-stop:
							return
						default:
						}
						tn := fmt.Sprintf("t%d", (w*2+i)%48) // twice as many tenants as writers: pins fall idle and are released
						_, tok, err := s.Begin(ctx, tn, pin.Blue)
						if err != nil {
							report(fmt.Errorf("Begin: %w", err))
							return
						}
						begun.Add(1)
						if i%4 == 0 {
							var n int
							lookMu.Lock()
							err := look.QueryRow(ctx, "SELECT count(*) FROM walpin_store.pins WHERE tenant = $1", tn).Scan(&n)
							lookMu.Unlock()
							if err != nil {
								report(err)
								return
							}
							if n == 0 {
								lost.Add(1)
							}
						}
						if err := s.Complete(ctx, tn, tok, 1); err != nil {
							report(fmt.Errorf("Complete: %w", err))
							return
						}
					}
				}()
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					n, err := runner.Release(ctx, pin.Blue, 1<<40)
					if err != nil {
						report(fmt.Errorf("Release: %w", err))
						return
					}
					released.Add(int64(n))
				}
			}()
			select {
			case err := <-fail:
				close(stop)
				wg.Wait()
				t.Fatal(err)
			case <-time.After(3 * time.Second):
			}
			close(stop)
			wg.Wait()
			t.Logf("%d transactions, %d pins released", begun.Load(), released.Load())
			if lost.Load() != 0 {
				t.Fatalf("%d transactions in flight had no pin", lost.Load())
			}
			if released.Load() == 0 {
				t.Fatal("nothing was released, so nothing was tested")
			}
		})
	}
}

// A store of walpin 0.43 is upgraded while a proxy of 0.43 keeps using it: that
// proxy's Begin, which locks the pin's row, still keeps the pin from being
// released, and a runner of 0.43, which does not know the advisory locks, is
// refused.
func TestUpgradeFromVersion1(t *testing.T) {
	ctx := context.Background()
	dsn := newDB(t)
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, schemaV1+"; INSERT INTO walpin_store.meta VALUES (1);"+
		"INSERT INTO walpin_store.pins (tenant, owner) VALUES ('old', 'blue'), ('idle', 'blue');"+
		"INSERT INTO walpin_store.txns (tenant, holder, started) VALUES ('old', 'h043', 1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, dsn, 0, nil); err == nil || !strings.Contains(err.Error(), "walpin store upgrade") {
		t.Fatalf("Open before the upgrade: %v", err)
	}
	from, steps, err := Upgrade(ctx, dsn, false)
	if err != nil || from != 1 || len(steps) != 2 || steps[0].To != 2 || steps[1].To != 3 {
		t.Fatalf("upgrade: from %d steps %v err %v", from, steps, err)
	}
	var fks, triggers int
	if err := c.QueryRow(ctx, "SELECT (SELECT count(*) FROM pg_constraint WHERE contype = 'f' AND connamespace = 'walpin_store'::regnamespace),"+
		" (SELECT count(*) FROM pg_trigger WHERE tgname = 'interlock_guard')").Scan(&fks, &triggers); err != nil || fks != 0 || triggers != 2 {
		t.Fatalf("after the upgrade: %d foreign keys, %d guard triggers, %v", fks, triggers, err)
	}

	// A runner of 0.43 deletes pins and condemns holders without the setting.
	var pe *pgconn.PgError
	if _, err := c.Exec(ctx, "DELETE FROM walpin_store.pins WHERE tenant = 'idle'"); !errors.As(err, &pe) || pe.Code != "55000" || !strings.Contains(pe.Message, "Upgrade the runner") {
		t.Fatalf("an old runner's release: %v", err)
	}
	if _, err := c.Exec(ctx, "INSERT INTO walpin_store.holders (id, until) VALUES ('h043', 1); UPDATE walpin_store.holders SET condemned = true WHERE id = 'h043'"); !errors.As(err, &pe) || pe.Code != "55000" {
		t.Fatalf("an old runner's condemn: %v", err)
	}

	s := mustOpen(t, dsn, 0, nil)
	// The record of the 0.43 proxy keeps its pin; the idle pin goes.
	if n, err := s.Release(ctx, pin.Blue, 1<<40); err != nil || n != 1 {
		t.Fatalf("release with a record in flight: %d %v", n, err)
	}
	if _, err := c.Exec(ctx, "DELETE FROM walpin_store.txns"); err != nil {
		t.Fatal(err)
	}
	// A Begin of 0.43 under way: it holds FOR KEY SHARE on the pin until it commits.
	old, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(ctx, "SELECT 1 FROM walpin_store.pins WHERE tenant = 'old' FOR KEY SHARE"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Release(ctx, pin.Blue, 1<<40); err != nil || n != 0 {
		t.Fatalf("release under a 0.43 Begin: %d %v", n, err)
	}
	if _, err := old.Exec(ctx, "INSERT INTO walpin_store.txns (tenant, holder, started) VALUES ('old', 'h043', 2)"); err != nil {
		t.Fatal(err)
	}
	if err := old.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Release(ctx, pin.Blue, 1<<40); err != nil || n != 0 {
		t.Fatalf("release with the 0.43 record in flight: %d %v", n, err)
	}
	// And the new proxy works on the same tenant.
	owner, tok, err := s.Begin(ctx, "old", pin.Green)
	if err != nil || owner != pin.Blue {
		t.Fatalf("Begin: %v %v", owner, err)
	}
	if err := s.Complete(ctx, "old", tok, 5); err != nil {
		t.Fatal(err)
	}
}

// A Release does not wait for a Begin and a Begin does not get past a drain:
// the two locks, seen from outside.
func TestInterlockLocks(t *testing.T) {
	ctx := context.Background()
	dsn := newStore(t)
	s := mustOpen(t, dsn, 0, nil)
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	_, tok, err := s.Begin(ctx, "a", pin.Blue)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(ctx, "a", tok, 1); err != nil {
		t.Fatal(err)
	}
	// Another proxy's Begin for "a" is under way: its shared lock is held.
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, lockBegin, []string{"a"}, "other"); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	if n, err := s.Release(ctx, pin.Blue, 1<<40); err != nil || n != 0 || time.Since(t0) > 2*time.Second {
		t.Fatalf("release under a Begin: %d %v after %v", n, err, time.Since(t0))
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Release(ctx, pin.Blue, 1<<40); err != nil || n != 1 {
		t.Fatalf("release afterwards: %d %v", n, err)
	}
}

// More idle pins than one Release transaction takes: all of them go, a chunk
// at a time.
func TestReleaseInChunks(t *testing.T) {
	ctx := context.Background()
	dsn := newStore(t)
	s := mustOpen(t, dsn, 0, nil)
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	want := 2*releaseChunk + 7
	if _, err := c.Exec(ctx, "INSERT INTO walpin_store.pins (tenant, owner) SELECT 't' || g, 'blue' FROM generate_series(1, $1) g", want); err != nil {
		t.Fatal(err)
	}
	// One of them has a Begin under way and one a record in flight: both stay.
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, lockBegin, []string{"t300"}, "other"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Begin(ctx, "t5", pin.Blue); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Release(ctx, pin.Blue, 1<<40); err != nil || n != want-2 {
		t.Fatalf("released %d of %d: %v", n, want-2, err)
	}
}

// A session reading the pins holds the lock the upgrade's first step needs.
// One try gives up after 5 s; Upgrade has to try again and finish once the
// session has gone, and report each step once.
func TestUpgradeTriesAgainWhenLocked(t *testing.T) {
	ctx := context.Background()
	dsn := newDB(t)
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, schemaV1+"; INSERT INTO walpin_store.meta VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, "BEGIN; SELECT count(*) FROM walpin_store.pins"); err != nil {
		t.Fatal(err)
	}
	old := upgradeTries
	defer func() { upgradeTries = old }()
	upgradeTries = 1
	if _, steps, err := Upgrade(ctx, dsn, false); err == nil || len(steps) != 0 || !strings.Contains(err.Error(), "lock") {
		t.Fatalf("one try against a held lock: steps %v err %v", steps, err)
	}
	upgradeTries = 4
	freed := make(chan struct{})
	go func() {
		defer close(freed)
		time.Sleep(6 * time.Second)
		c.Exec(ctx, "ROLLBACK")
	}()
	from, steps, err := Upgrade(ctx, dsn, false)
	<-freed
	if err != nil || from != 1 || len(steps) != 2 || steps[0].To != 2 || steps[1].To != 3 {
		t.Fatalf("upgrade: from %d steps %v err %v", from, steps, err)
	}
}
