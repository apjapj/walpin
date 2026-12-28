package postgres

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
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

// The statements that end a transaction find its record through the primary
// key whatever the table's statistics say. Analysed with a few records in it,
// as a table is just after it comes into use, the planner used to pick the
// index on tenant, and each record then cost a scan of all its tenant's
// entries once the table had grown. Vacuumed and analysed with no record in
// it, as a table is between its slots, and not truncated since, the planner
// took it to hold one row and read the whole table for every batch.
func TestEndingARecordUsesThePrimaryKey(t *testing.T) {
	t.Run("analysed with a few records", func(t *testing.T) {
		endingARecordUsesThePrimaryKey(t, "id NOT IN (SELECT id FROM walpin_store.txns_2 ORDER BY id DESC LIMIT 5)")
	})
	t.Run("analysed empty", func(t *testing.T) { endingARecordUsesThePrimaryKey(t, "true") })
}

var pkeyLookup = regexp.MustCompile(`txns_2_pkey[^\n]*\n\s+Index Cond: \(+id = `)

func endingARecordUsesThePrimaryKey(t *testing.T, ended string) {
	dsn := newStore(t)
	ctx := context.Background()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, `
ALTER TABLE walpin_store.txns_2 SET (autovacuum_enabled = off);
INSERT INTO walpin_store.pins (tenant, owner) SELECT 'tenant_' || g, 'blue' FROM generate_series(0, 31) g;
INSERT INTO walpin_store.txns_2 (tenant, holder, started)
  SELECT 'tenant_' || g % 32, 'holder_' || g % 2, g FROM generate_series(1, 6000) g;
DELETE FROM walpin_store.txns_2 WHERE `+ended); err != nil {
		t.Fatal(err)
	}
	// TRUNCATE off: under load vacuum does not get the lock to give the pages back.
	for _, sql := range []string{"VACUUM (TRUNCATE off) walpin_store.txns_2", "ANALYZE walpin_store.txns_2"} {
		if _, err := c.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	// The table grows and is not analysed again: 150,000 records, all but a few ended.
	if _, err := c.Exec(ctx, `
INSERT INTO walpin_store.txns_2 (tenant, holder, started)
  SELECT 'tenant_' || g % 32, 'holder_' || g % 2, g FROM generate_series(1, 150000) g;
DELETE FROM walpin_store.txns_2 WHERE id % 100 <> 0`); err != nil {
		t.Fatal(err)
	}
	var ids []int64
	var tenants []string
	if err := c.QueryRow(ctx, `SELECT array_agg(id), array_agg(tenant) FROM (
  SELECT id, tenant FROM walpin_store.txns_2 WHERE holder = 'holder_0' ORDER BY id DESC LIMIT 64) s`).Scan(&ids, &tenants); err != nil {
		t.Fatal(err)
	}
	lsns, writes, partOf := make([]int64, len(ids)), make([]bool, len(ids)), make([]int32, len(ids))
	for i := range ids {
		lsns[i], writes[i], partOf[i] = 1000, true, 2
	}
	for name, st := range map[string]struct {
		sql  string
		args []any
	}{
		"delete":   {deleteSQL(2), []any{ids[0], tenants[0], "holder_0"}},
		"complete": {completeSQL(2, 0), []any{ids[0], tenants[0], "holder_0", int64(1000), int64(1)}},
		"batch":    {completeBatchSQL([parts]bool{2: true}, 0), []any{ids, tenants, lsns, "holder_0", int64(1), writes, partOf}},
	} {
		// The simple protocol puts the values into the statement, as a custom plan does.
		// endMode is how they are sent: planned at each execution.
		for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeSimpleProtocol, endMode} {
			tx, err := c.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := tx.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF, TIMING OFF) "+st.sql, append([]any{mode}, st.args...)...)
			if err != nil {
				t.Fatal(err)
			}
			var plan strings.Builder
			for rows.Next() {
				var line string
				if err := rows.Scan(&line); err != nil {
					t.Fatal(err)
				}
				plan.WriteString(line + "\n")
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			p := plan.String()
			if !pkeyLookup.MatchString(p) || strings.Contains(p, "txns_2_tenant") || strings.Contains(p, "txns_2_holder") || strings.Contains(p, "Seq Scan on txns_2") {
				t.Errorf("%s (mode %v) does not find its record through the primary key alone:\n%s", name, mode, p)
			}
		}
	}
}

// A batch of Begins does not wait for one tenant's lock while it holds
// another's: with a drain's lock held on "held", the Begins of "free" in the
// same batch are answered at once, and those of "held" when the lock goes.
func TestBeginBatchDoesNotWaitHoldingLocks(t *testing.T) {
	ctx := context.Background()
	s := mustOpen(t, newStore(t), 0, nil)
	for _, tn := range []string{"free", "held"} {
		_, tok, _, err := s.BeginEpoch(ctx, tn, pin.Blue)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.CompleteRead(ctx, tn, tok); err != nil {
			t.Fatal(err)
		}
	}
	c, err := pgx.Connect(ctx, s.pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, lockPinExclusive, "held"); err != nil {
		t.Fatal(err)
	}
	var reqs []*beginReq
	for _, tn := range []string{"held", "free", "held", "free"} {
		reqs = append(reqs, &beginReq{tenant: tn, preferred: pin.Blue, now: s.now().UnixNano(), done: make(chan beginRes, 1)})
	}
	flushed := make(chan struct{})
	go func(batch []*beginReq) { s.flushBegins(batch); close(flushed) }(append([]*beginReq(nil), reqs...))
	for _, i := range []int{1, 3} {
		select {
		case res := <-reqs[i].done:
			if res.err != nil || res.tok == nil {
				t.Fatalf("Begin of free: %+v", res)
			}
			if err := s.CompleteRead(ctx, "free", pin.Token(*res.tok)); err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a Begin of the free tenant waited for the held one")
		}
	}
	// The other tenant's lock is not held while the batch waits for "held".
	var locks int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND classid = `+pinLockClass+` AND objid = hashtext('free')::oid AND granted`).Scan(&locks); err != nil || locks != 0 {
		t.Fatalf("locks on the free tenant while waiting for the held one: %d, %v", locks, err)
	}
	select {
	case res := <-reqs[0].done:
		t.Fatalf("a Begin of the held tenant was answered under the drain's lock: %+v", res)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{0, 2} {
		select {
		case res := <-reqs[i].done:
			if res.err != nil || res.tok == nil {
				t.Fatalf("Begin of held: %+v", res)
			}
			if err := s.CompleteRead(ctx, "held", pin.Token(*res.tok)); err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a Begin of the held tenant was not answered after the lock went")
		}
	}
	<-flushed
	if got := s.beginWaits.Load(); got != 2 {
		t.Fatalf("beginWaits = %d, want 2", got)
	}
	var b strings.Builder
	s.WriteMetrics(&b)
	for _, want := range []string{"walpin_store_begin_lock_waits_total 2\n", "walpin_store_begin_lock_wait_seconds_count 2\n"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("metrics lack %q", want)
		}
	}
}

// Listing the pins takes each tenant's highest position through the index on
// (tenant, lsn) and reads no table in full, whatever the statistics say: with
// 1,024 clients the view it replaced read every position recorded, and held
// its lock on the record tables for up to 0.75 s.
func TestListingPinsReadsTheIndexOnly(t *testing.T) {
	t.Run("analysed with a few positions", func(t *testing.T) { listingPinsReadsTheIndexOnly(t, 5) })
	t.Run("analysed empty", func(t *testing.T) { listingPinsReadsTheIndexOnly(t, 0) })
}

func listingPinsReadsTheIndexOnly(t *testing.T, kept int) {
	dsn := newStore(t)
	ctx := context.Background()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, fmt.Sprintf(`
ALTER TABLE walpin_store.prog_1 SET (autovacuum_enabled = off);
INSERT INTO walpin_store.pins (tenant, owner) SELECT 'tenant_' || g, 'blue' FROM generate_series(0, 31) g;
INSERT INTO walpin_store.prog_1 SELECT 'tenant_' || g %% 32, 'blue', g, g FROM generate_series(1, 6000) g;
DELETE FROM walpin_store.prog_1 WHERE lsn > %d`, kept)); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{"VACUUM (TRUNCATE off) walpin_store.prog_1", "ANALYZE walpin_store.prog_1",
		"INSERT INTO walpin_store.prog_1 SELECT 'tenant_' || g % 32, 'blue', g, g + 7 FROM generate_series(10000, 160000) g"} {
		if _, err := c.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, listSettings); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF, TIMING OFF) "+listPinsSQL)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	p := strings.Join(lines, "\n")
	if strings.Count(p, "Index Scan Backward using prog_") != parts || strings.Contains(p, "Seq Scan on prog_") || strings.Contains(p, "Bitmap") {
		t.Errorf("listing the pins does not take the highest position through the index:\n%s", p)
	}
	// And it answers: tenant_0's highest position is 160000, recorded at 160007.
	var lsn, at int64
	if err := tx.QueryRow(ctx, "SELECT lsn, last_write FROM ("+strings.Replace(listPinsSQL,
		"greatest(p.lsn, coalesce(m.lsn, 0)), greatest(p.last_write, coalesce(m.at, 0))",
		"greatest(p.lsn, coalesce(m.lsn, 0)) AS lsn, greatest(p.last_write, coalesce(m.at, 0)) AS last_write", 1)+
		") s WHERE tenant = 'tenant_0'").Scan(&lsn, &at); err != nil || lsn != 160000 || at != 160007 {
		t.Errorf("tenant_0: position %d at %d, %v; want 160000 at 160007", lsn, at, err)
	}
}

// Release asks whether a pin has a position beyond the confirmed one, or one
// written within the hold time: by the highest position in each table first,
// and only then by the write times of the rest.
func TestReleaseLooksAtTheHighestPositionFirst(t *testing.T) {
	dsn := newStore(t)
	ctx := context.Background()
	s := mustOpen(t, dsn, 100*time.Nanosecond, func() time.Time { return time.Unix(0, 1000) })
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	// quiet: all confirmed and old. ahead: its highest is beyond 50. late: a
	// lower position was written last (two proxies, clocks apart). fresh: its
	// highest was just written. Hold time: written after 900.
	if _, err := c.Exec(ctx, `
INSERT INTO walpin_store.pins (tenant, owner) SELECT x, 'blue' FROM unnest(ARRAY['quiet', 'ahead', 'late', 'fresh']) x;
INSERT INTO walpin_store.prog_1 VALUES ('quiet', 'blue', 10, 10), ('quiet', 'blue', 20, 20),
	('ahead', 'blue', 10, 10), ('late', 'blue', 10, 950), ('late', 'blue', 20, 20);
INSERT INTO walpin_store.prog_2 VALUES ('ahead', 'blue', 60, 60);
INSERT INTO walpin_store.prog_0 VALUES ('fresh', 'blue', 30, 950), ('quiet', 'blue', 5, 5)`); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Release(ctx, pin.Blue, 50); err != nil || n != 1 {
		t.Fatalf("released %d pins, %v; want 1", n, err)
	}
	var left string
	if err := c.QueryRow(ctx, "SELECT string_agg(tenant, ' ' ORDER BY tenant) FROM walpin_store.pins").Scan(&left); err != nil || left != "ahead fresh late" {
		t.Fatalf("pins left: %q, %v; want ahead fresh late", left, err)
	}

	// And each lookup stays on the index, whatever the statistics say: taken
	// while the tables were empty, and taken full.
	for i := 0; i < parts; i++ {
		if _, err := c.Exec(ctx, fmt.Sprintf(`
ALTER TABLE walpin_store.prog_%[1]d SET (autovacuum_enabled = off);
TRUNCATE walpin_store.prog_%[1]d;
ANALYZE walpin_store.prog_%[1]d;
INSERT INTO walpin_store.prog_%[1]d SELECT 'tenant_' || g %% 32, 'blue', g, g FROM generate_series(%[2]d, %[3]d) g`, i, i*60000+1, (i+1)*60000)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Exec(ctx, `INSERT INTO walpin_store.pins (tenant, owner) SELECT 'tenant_' || g, 'blue' FROM generate_series(0, 31) g;
SET plan_cache_mode = force_generic_plan;
`+strings.ReplaceAll(listSettings, "SET LOCAL", "SET")+`;
PREPARE rel(text, bigint, bigint, bigint) AS SELECT tenant FROM walpin_store.pins
	WHERE owner = $1 AND lsn <= $2 AND last_write <= $3 AND (drain_id = 0 OR drain_until <= $4) AND `+idle+" AND "+noneAhead); err != nil {
		t.Fatal(err)
	}
	for _, stats := range []string{"taken empty", "taken full"} {
		for _, confirmed := range []int{100000, 200000} { // most pins skipped at once; every position walked
			rows, err := c.Query(ctx, fmt.Sprintf("EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF) EXECUTE rel('blue', %d, 1000000, 0)", confirmed))
			if err != nil {
				t.Fatal(err)
			}
			lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				t.Fatal(err)
			}
			p := strings.Join(lines, "\n")
			if strings.Count(p, "Index Scan Backward using prog_") != 2*parts || strings.Contains(p, "Seq Scan on prog_") || strings.Contains(p, "Bitmap") || strings.Contains(p, "Sort") {
				t.Errorf("statistics %s, confirmed %d: release does not read the positions through the index from the highest down:\n%s", stats, confirmed, p)
			}
		}
		if _, err := c.Exec(ctx, "ANALYZE walpin_store.prog_0; ANALYZE walpin_store.prog_1; ANALYZE walpin_store.prog_2; ANALYZE walpin_store.pins"); err != nil {
			t.Fatal(err)
		}
	}
}
