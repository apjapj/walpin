package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/pin"
)

func TestToken(t *testing.T) {
	for _, id := range []int64{1, 2, 12345678901234} {
		for part := range parts {
			gotID, gotPart, ok := untoken(token(id, part))
			if !ok || gotID != id || gotPart != part {
				t.Fatalf("token(%d, %d) came back as %d, %d, %v", id, part, gotID, gotPart, ok)
			}
		}
	}
	if _, _, ok := untoken(7); ok { // part 3
		t.Fatal("part 3 accepted")
	}
	if _, _, ok := untoken(-4); ok {
		t.Fatal("a negative token accepted")
	}
	if partAt(0) != 0 || partAt(slotSeconds*1e9) != 1 || partAt(3*slotSeconds*1e9+5) != 0 {
		t.Fatal("partAt")
	}
}

// A write's position is recorded beside the pin, not in it; the pin waits for
// it all the same; and when its table comes up for use again the position is
// folded into the pin and both tables are truncated.
func TestPositionsAndRotation(t *testing.T) {
	ctx := context.Background()
	dsn := newStore(t)
	var clock atomic.Int64
	clock.Store(int64(1000 * parts * slotSeconds * time.Second)) // the start of a slot of table 0
	now := func() time.Time { return time.Unix(0, clock.Load()) }
	s := mustOpen(t, dsn, 0, now)
	s.wall = now
	count := func(q string) (n int64) {
		t.Helper()
		if err := s.pool.QueryRow(ctx, q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	_, tok, err := s.Begin(ctx, "acme", pin.Blue)
	if err != nil {
		t.Fatal(err)
	}
	_, long, err := s.Begin(ctx, "slow", pin.Blue)
	if err != nil {
		t.Fatal(err)
	}
	if n := count("SELECT count(*) FROM walpin_store.txns_0"); n != 2 {
		t.Fatalf("%d records in txns_0, want 2", n)
	}
	if err := s.Complete(ctx, "acme", tok, 500); err != nil {
		t.Fatal(err)
	}
	if lsn, pos := count("SELECT lsn FROM walpin_store.pins WHERE tenant = 'acme'"), count("SELECT lsn FROM walpin_store.prog_0 WHERE tenant = 'acme' AND owner = 'blue'"); lsn != 0 || pos != 500 {
		t.Fatalf("pin lsn %d, position %d; want 0 and 500", lsn, pos)
	}
	// A position left by an earlier pin of the tenant on the other cluster is not this pin's.
	if _, err := s.pool.Exec(ctx, "INSERT INTO walpin_store.prog_1 (tenant, owner, lsn, at) VALUES ('acme', 'green', 999999, 1)"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Release(ctx, pin.Blue, 499); err != nil || n != 0 {
		t.Fatalf("released before the position was confirmed: %d %v", n, err)
	}
	snap, err := s.Snapshot(ctx)
	if err != nil || len(snap.Pins) != 2 || snap.Pins[0].Tenant != "acme" || snap.Pins[0].LSN != 500 || snap.Pins[0].LastWrite.IsZero() || snap.Pins[1].InFlight != 1 {
		t.Fatalf("snapshot: %+v %v", snap.Pins, err)
	}

	// Two slots on, table 0 is the next to be written: it is emptied. The long
	// transaction's record is still in txns_0, so that one stays.
	clock.Add(int64(2 * slotSeconds * time.Second))
	if n, err := s.Release(ctx, pin.Blue, 499); err != nil || n != 0 {
		t.Fatalf("release: %d %v", n, err)
	}
	if lsn, size := count("SELECT lsn FROM walpin_store.pins WHERE tenant = 'acme'"), count("SELECT pg_relation_size('walpin_store.prog_0')"); lsn != 500 || size != 0 {
		t.Fatalf("after the fold: pin lsn %d, prog_0 %d bytes; want 500 and 0", lsn, size)
	}
	if n := count("SELECT count(*) FROM walpin_store.txns_0"); n != 1 || s.rotateOK.Load() == 0 {
		t.Fatalf("txns_0 has %d records, want the long one; last good rotation %d", n, s.rotateOK.Load())
	}
	if n, err := s.Release(ctx, pin.Blue, 500); err != nil || n != 1 {
		t.Fatalf("released once confirmed: %d %v", n, err)
	}

	// The long transaction ends: its record is found in the table it began in,
	// its position goes to the table of now, and next time round txns_0 goes.
	if err := s.Complete(ctx, "slow", long, 700); err != nil {
		t.Fatal(err)
	}
	if n := count("SELECT count(*) FROM walpin_store.prog_2 WHERE tenant = 'slow'"); n != 1 {
		t.Fatalf("%d positions in prog_2, want 1", n)
	}
	if err := s.Complete(ctx, "slow", long, 700); !errors.Is(err, pin.ErrUnknownToken) {
		t.Fatalf("second Complete: %v", err)
	}
	clock.Add(int64(rotateEvery))
	if n, err := s.Release(ctx, pin.Blue, 699); err != nil || n != 0 {
		t.Fatalf("release: %d %v", n, err)
	}
	if size := count("SELECT pg_relation_size('walpin_store.txns_0')"); size != 0 {
		t.Fatalf("txns_0 not truncated: %d bytes", size)
	}
	// A drain waits for the position too.
	id, _, pinned, err := s.StartDrain(ctx, "slow", time.Minute)
	if err != nil || !pinned {
		t.Fatalf("StartDrain: %v %v", pinned, err)
	}
	if done, err := s.FinishDrain(ctx, "slow", id, 699); err != nil || done {
		t.Fatalf("drain finished before the position: %v %v", done, err)
	}
	if done, err := s.FinishDrain(ctx, "slow", id, 700); err != nil || !done {
		t.Fatalf("drain: %v %v", done, err)
	}
}

// A proxy of walpin 0.43 on the same store: its record is in the table txns
// and it advances the pin itself. Release, the reaper and status count both.
func TestOldAndNewRecordsTogether(t *testing.T) {
	ctx := context.Background()
	dsn := newStore(t)
	s := mustOpen(t, dsn, 0, nil)
	if _, _, err := s.Begin(ctx, "shared", pin.Blue); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, "INSERT INTO walpin_store.pins (tenant, owner) VALUES ('old', 'blue');"+
		"INSERT INTO walpin_store.txns (tenant, holder, started) VALUES ('old', 'h043', 5), ('shared', 'h043', 5)"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Release(ctx, pin.Blue, 1<<40); err != nil || n != 0 {
		t.Fatalf("released under records of both kinds: %d %v", n, err)
	}
	snap, err := s.Snapshot(ctx)
	if err != nil || len(snap.Pins) != 2 || snap.Pins[0].InFlight != 1 || snap.Pins[1].InFlight != 2 {
		t.Fatalf("snapshot: %+v %v", snap.Pins, err)
	}
	// The 0.43 proxy ends its transactions as it always did.
	if _, err := s.pool.Exec(ctx, "DELETE FROM walpin_store.txns; UPDATE walpin_store.pins SET lsn = 42, last_write = 1 WHERE tenant = 'old'"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Release(ctx, pin.Blue, 41); err != nil || n != 0 {
		t.Fatalf("released before the old proxy's position: %d %v", n, err)
	}
	if n, err := s.Release(ctx, pin.Blue, 42); err != nil || n != 1 {
		t.Fatalf("released the old proxy's pin: %d %v", n, err)
	}
}

// Tables are emptied all the time, the one being written included, while
// transactions end in them: no position may be lost. Every write here ends at
// a position above 0, so a Release for position 0 must never drop a pin; if a
// fold or a truncate lost a position, or a Release looked at a table just
// emptied with a snapshot from before, it would.
func TestRotationLosesNoPosition(t *testing.T) {
	ctx := context.Background()
	dsn := newStore(t)
	s := mustOpen(t, dsn, 0, nil)
	runner := mustOpen(t, dsn, 0, nil)
	stop := make(chan struct{})
	fail := make(chan error, 1)
	report := func(err error) {
		select {
		case fail <- err:
		default:
		}
	}
	var wg sync.WaitGroup
	var next, done, folds atomic.Int64
	var acked [64]atomic.Int64 // more tenants than writers: most pins are idle, so releasable if a position is lost
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				k := (w*8 + i) % len(acked)
				tn := fmt.Sprintf("t%d", k)
				_, tok, err := s.Begin(ctx, tn, pin.Blue)
				if err != nil {
					report(fmt.Errorf("Begin: %w", err))
					return
				}
				lsn := next.Add(1)
				if err := s.Complete(ctx, tn, tok, pin.LSN(lsn)); err != nil {
					report(fmt.Errorf("Complete: %w", err))
					return
				}
				for {
					old := acked[k].Load()
					if old >= lsn || acked[k].CompareAndSwap(old, lsn) {
						break
					}
				}
				done.Add(1)
			}
		}()
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if err := runner.empty(ctx, i%parts); err == nil {
				folds.Add(1)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if n, err := runner.Release(ctx, pin.Blue, 0); err != nil || n != 0 {
				report(fmt.Errorf("Release for position 0 dropped %d pins: %v", n, err))
				return
			}
		}
	}()
	select {
	case err := <-fail:
		close(stop)
		wg.Wait()
		t.Fatal(err)
	case <-time.After(4 * time.Second):
	}
	close(stop)
	wg.Wait()
	select {
	case err := <-fail:
		t.Fatal(err)
	default:
	}
	t.Logf("%d transactions, %d tables emptied", done.Load(), folds.Load())
	if folds.Load() < 10 {
		t.Fatalf("only %d tables emptied: nothing was tested", folds.Load())
	}
	for k := range acked {
		var lsn int64
		if err := s.pool.QueryRow(ctx, "SELECT lsn FROM walpin_store.pins_now WHERE tenant = $1", fmt.Sprintf("t%d", k)).Scan(&lsn); err != nil || lsn != acked[k].Load() {
			t.Fatalf("t%d: position %d, last acked %d, %v", k, lsn, acked[k].Load(), err)
		}
	}
}

// A dump of the store's database holds a lock on every table. While it runs
// the runner cannot empty a rotating table: it must count the failure, lose
// nothing, go on releasing, and empty the table once the dump has ended.
func TestRotationWaitsForADump(t *testing.T) {
	ctx := context.Background()
	dsn := newStore(t)
	var clock atomic.Int64
	clock.Store(int64(1000 * parts * slotSeconds * time.Second)) // the start of a slot of table 0
	now := func() time.Time { return time.Unix(0, clock.Load()) }
	s := mustOpen(t, dsn, 0, now)
	s.wall = now
	_, tok, err := s.Begin(ctx, "acme", pin.Blue)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(ctx, "acme", tok, 500); err != nil {
		t.Fatal(err)
	}
	dump, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer dump.Close(ctx)
	if _, err := dump.Exec(ctx, "BEGIN; LOCK TABLE walpin_store.prog_0, walpin_store.txns_0, walpin_store.pins IN ACCESS SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	// Two slots on, table 0 is the next to be written and so the one to empty.
	clock.Add(int64(2 * slotSeconds * time.Second))
	if n, err := s.Release(ctx, pin.Blue, 499); err != nil || n != 0 {
		t.Fatalf("release under the dump, position not reached: %d %v", n, err)
	}
	var kept int64
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM walpin_store.prog_0").Scan(&kept); err != nil || kept != 1 {
		t.Fatalf("positions in prog_0 under the dump: %d %v, want 1", kept, err)
	}
	if s.rotateFails.Load() != 1 || s.rotateOK.Load() != 0 {
		t.Fatalf("under the dump: %d failures, last success %d; want 1 and none", s.rotateFails.Load(), s.rotateOK.Load())
	}
	if _, err := dump.Exec(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	clock.Add(int64(rotateEvery))
	if n, err := s.Release(ctx, pin.Blue, 500); err != nil || n != 1 {
		t.Fatalf("release after the dump: %d %v, want 1", n, err)
	}
	if s.rotateOK.Load() == 0 {
		t.Fatal("the table was not emptied after the dump ended")
	}
}
