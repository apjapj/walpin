package postgres

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Since schema version 3 a transaction no longer touches its tenant's pin row.
//
// Its in-flight record goes into one of three tables, txns_0 to txns_2, chosen
// by the clock: each is written for one slot, then left alone for two. Its end
// deletes that record and, for a write, inserts the position reached into one
// of prog_0 to prog_2, chosen the same way. The pin's own lsn and last_write
// are brought up to date only when a table is about to be used again: the
// runner folds prog_n into the pins and truncates it, and truncates txns_n if
// no record is left in it (rotate).
//
// So the pin row is written when the pin is made, by a drain, and once per
// rotation, and the rows a transaction makes go with a TRUNCATE, which needs
// no vacuum. Before, every transaction left a dead version of its pin row
// and a dead record; while any session on the server held an old snapshot (a
// dump, a client left in a transaction, a replication slot) none could be
// removed and the store slowed to a crawl (loadlab, walpin-churn).
//
// What a pin waits for is therefore the pin's lsn and every position recorded
// for it since: Release, FinishDrain and Snapshot read both (the positions
// view). A position carries the owner it was written on, so that one left
// over from an earlier pin of the same tenant on the other cluster is not
// compared with the wrong cluster's WAL.
//
// The choice of table depends on this host's clock only for tidiness: a
// record or a position written to a table outside its slot is as good as any
// other, and a table is only truncated under a lock that waits for whoever
// is writing to it. The slot is far longer than the clock difference the
// store accepts (WithMaxClockSkew).
//
// The table txns without a number is where proxies of walpin up to 0.43 keep
// their records; they also still update the pin themselves. Both are read
// here as before, so they can share the store while they are replaced.
const (
	parts       = 3
	slotSeconds = 30
	// rotateEvery is how often one Store looks whether a table can be emptied.
	rotateEvery = 5 * time.Second
)

// partAt is the table written at time t (nanoseconds).
func partAt(t int64) int { return int((t / (slotSeconds * 1e9)) % parts) }

// token packs a record's number and its table. Part 3 is never given out.
func token(id int64, part int) int64 { return id<<2 | int64(part) }

func untoken(t int64) (id int64, part int, ok bool) {
	return t >> 2, int(t & 3), t >= 0 && t&3 < parts
}

var partsSchema = `
ALTER TABLE walpin_store.holders ADD version text NOT NULL DEFAULT '';
CREATE SEQUENCE walpin_store.txn_ids;
` + partTables + `
CREATE VIEW walpin_store.inflight AS
	SELECT id, tenant, holder, started FROM walpin_store.txns
	UNION ALL SELECT id, tenant, holder, started FROM walpin_store.txns_0
	UNION ALL SELECT id, tenant, holder, started FROM walpin_store.txns_1
	UNION ALL SELECT id, tenant, holder, started FROM walpin_store.txns_2;
CREATE VIEW walpin_store.positions AS
	SELECT tenant, owner, lsn, at FROM walpin_store.prog_0
	UNION ALL SELECT tenant, owner, lsn, at FROM walpin_store.prog_1
	UNION ALL SELECT tenant, owner, lsn, at FROM walpin_store.prog_2;
CREATE VIEW walpin_store.pins_now AS
	SELECT p.tenant, p.owner,
		greatest(p.lsn, coalesce((SELECT max(g.lsn) FROM walpin_store.positions g WHERE g.tenant = p.tenant AND g.owner = p.owner), 0)) AS lsn,
		greatest(p.last_write, coalesce((SELECT max(g.at) FROM walpin_store.positions g WHERE g.tenant = p.tenant AND g.owner = p.owner), 0)) AS last_write,
		p.drain_id, p.drain_until
	FROM walpin_store.pins p;
`

var partTables = func() string {
	var b strings.Builder
	for n := range parts {
		fmt.Fprintf(&b, `
CREATE TABLE walpin_store.txns_%[1]d (
	id      bigint PRIMARY KEY DEFAULT nextval('walpin_store.txn_ids'),
	tenant  text NOT NULL,
	holder  text NOT NULL,
	started bigint NOT NULL
);
CREATE INDEX txns_%[1]d_tenant ON walpin_store.txns_%[1]d (tenant);
CREATE INDEX txns_%[1]d_holder ON walpin_store.txns_%[1]d (holder);
CREATE TABLE walpin_store.prog_%[1]d (
	tenant text NOT NULL,
	owner  text NOT NULL,
	lsn    bigint NOT NULL,
	at     bigint NOT NULL
);
CREATE INDEX prog_%[1]d_tenant ON walpin_store.prog_%[1]d (tenant, lsn);`, n)
	}
	return b.String()
}()

// listSettings are set for the transaction that lists. Without jit: the
// planner's cost for these statements is high enough for it to compile them,
// which took longer than running them (about 240 ms against 3). Without bitmap
// scans and sorts: for a prog table it takes to be small, the planner would
// fetch all of a tenant's positions and sort them to find the highest, where
// the index gives it in order.
const listSettings = "SET LOCAL jit = off; SET LOCAL enable_bitmapscan = off; SET LOCAL enable_sort = off"

// listPinsSQL lists the pins with the positions recorded since they were last
// folded in. For each pin it takes, from each prog table, the one row with the
// highest position, through the index on (tenant, lsn): three index lookups a
// pin whatever the tables hold. The view pins_now asked for max(at) as well,
// which no index answers, and read every position of every tenant for it
// (3.4 million rows in a store filled as by 1,024 clients). The last write is
// therefore the time recorded with the highest position. With several proxies
// writing for one tenant that can be a little older than the latest time
// recorded, by what their clocks and their batches differ; it is shown by
// walpin status and exported as an age, and nothing is decided on it.
var listPinsSQL = func() string {
	var b strings.Builder
	b.WriteString(`SELECT p.tenant, p.owner, greatest(p.lsn, coalesce(m.lsn, 0)), greatest(p.last_write, coalesce(m.at, 0)),
	p.drain_id, p.drain_until
FROM walpin_store.pins p LEFT JOIN LATERAL (SELECT max(x.lsn) AS lsn, max(x.at) AS at FROM (`)
	for n := range parts {
		if n > 0 {
			b.WriteString(" UNION ALL")
		}
		fmt.Fprintf(&b, `
	(SELECT g.lsn, g.at FROM walpin_store.prog_%d g WHERE g.tenant = p.tenant AND g.owner = p.owner
	 ORDER BY g.tenant DESC, g.lsn DESC LIMIT 1)`, n)
	}
	b.WriteString(") x) m ON true ORDER BY p.tenant")
	return b.String()
}()

// listInFlightSQL counts the transactions in flight for each tenant and for
// each holder, with the oldest start, in one pass over the record tables.
// Asked for each pin and each holder through the indexes on tenant and holder,
// as before, every count walked the index entries of the records ended since
// the table's turn began.
const listInFlightSQL = `SELECT grouping(t.holder) = 0, t.tenant, t.holder, count(*), coalesce(min(t.started), 0)
FROM walpin_store.inflight t GROUP BY GROUPING SETS ((t.tenant), (t.holder))`

// inPart rewrites a statement written for the table txns to use txns_<part>.
func inPart(sql string, part int) string {
	return strings.ReplaceAll(sql, "walpin_store.txns ", fmt.Sprintf("walpin_store.txns_%d ", part))
}

func perPart(sql string) (out [parts]string) {
	for n := range parts {
		out[n] = inPart(sql, n)
	}
	return out
}

// noneAhead: no position recorded for the pin is beyond $2 or was written
// after $3. It looks at the highest position in each table first, which the
// index on (tenant, lsn) hands over at once: under load that one is beyond $2
// or just written, and the pin is skipped. Only when none is does it walk the
// tenant's positions, from the highest down, for a later write time (no index
// has the time). Asked as one NOT EXISTS over all positions it walked them
// for every pin, 19 to 40 ms a call with 1,024 clients; asked as
// EXISTS inside a CASE, PostgreSQL read whole tables for each pin once it had
// fresh statistics (loadlab, walpin-listing, 28 December 2026). The ORDER BY
// and the scalar form keep each lookup on the index.
var noneAhead = func() string {
	const from = " FROM walpin_store.prog_%d g WHERE g.tenant = pins.tenant AND g.owner = pins.owner"
	const highest = " ORDER BY g.tenant DESC, g.lsn DESC LIMIT 1)"
	var top, late []string
	for n := 0; n < parts; n++ {
		top = append(top, fmt.Sprintf("coalesce((SELECT g.lsn > $2 OR g.at > $3"+from+highest+", false)", n))
		late = append(late, fmt.Sprintf("(SELECT true"+from+" AND g.at > $3"+highest+" IS NULL", n))
	}
	return "CASE WHEN " + strings.Join(top, " OR ") + " THEN false ELSE " + strings.Join(late, " AND ") + " END"
}()

// idle: the pin has no transaction in flight. ahead: a position recorded for
// it is beyond $2, or was written after $3 (Release) or beyond $4 (a drain).
const (
	idle         = "NOT EXISTS (SELECT 1 FROM walpin_store.inflight t WHERE t.tenant = pins.tenant)"
	noneAheadOf4 = "NOT EXISTS (SELECT 1 FROM walpin_store.positions g WHERE g.tenant = pins.tenant AND g.owner = pins.owner AND g.lsn > $4)"
)

// A record is deleted by its number, through the primary key; its tenant and
// holder are only checked on the row found. Each is written with an empty
// string appended (tenantIs, holderIs) so that the planner cannot look the
// record up through the index on tenant or on holder instead. It did: when a table was last
// analysed with a few records in it (just after it came into use), every
// index looked equally cheap, and until the next analyse each record deleted
// cost a scan of all its tenant's entries in txns_<n>_tenant, the ended ones
// included. A full batch then took 300 ms instead of 3, the batches of one
// proxy ran one at a time, and its queue passed the store timeout (loadlab,
// walpin-finish, 25 December 2026).
const (
	tenantIs = "tenant || '' ="
	holderIs = "holder || '' ="
)

// endMode is how the statements that end a record are sent: planned at every
// execution, with their values, not once per connection. A plan kept from when
// a table was small reads all of it for each record once it has grown, and
// nothing tells PostgreSQL to plan again until the next analyse or truncate.
// Planning one costs a fraction of a millisecond.
const endMode = pgx.QueryExecModeCacheDescribe

// deleteSQL removes one record from txns_<part>.
func deleteSQL(part int) string {
	return fmt.Sprintf("DELETE FROM walpin_store.txns_%d WHERE id = $1 AND %s $2 AND %s $3", part, tenantIs, holderIs)
}

// completeSQL ends a write whose record is in txns_<from>, recording its
// position in prog_<to>. Only if the record was there; an unknown token
// changes nothing. The holder is matched too, as in deleteTxn.
func completeSQL(from, to int) string {
	return fmt.Sprintf(`WITH d AS (
  %s RETURNING 1
), u AS (
  INSERT INTO walpin_store.prog_%d (tenant, owner, lsn, at)
  SELECT p.tenant, p.owner, $4, $5 FROM d, walpin_store.pins p WHERE p.tenant = $2
)
SELECT EXISTS (SELECT 1 FROM d)`, deleteSQL(from), to)
}

// completeBatchSQL ends many transactions at once: it deletes the records, in
// the tables named by used, and records for each tenant that wrote the highest
// position among its records that were there, in prog_<to>. One statement, so
// a record never goes without its position. It returns what it deleted.
//
// The delete does not join the batch: it takes the records whose id is in the
// batch and checks each one's table and tenant by its place there (ids come
// from one sequence, so an id is in the batch once). With a join the planner
// chose which side to start from by how many rows it took the table to hold,
// and a table that vacuum had found empty (it is, between its slots) and that
// had not been truncated since was taken to hold one: the plan read the whole
// table for every batch, the ended records included, 1 to 5 s a batch late in
// a slot (loadlab, walpin-finish, 27 December 2026, 1,024 clients). Now the
// only choice left is how to find the ids, and endMode has that made for the
// table as it is.
func completeBatchSQL(used [parts]bool, to int) string {
	var b strings.Builder
	b.WriteString(`WITH b AS (
  SELECT * FROM unnest($1::bigint[], $2::text[], $3::bigint[], $6::boolean[], $7::int[]) AS t(id, tenant, lsn, write, part)
)`)
	var all []string
	for n, u := range used {
		if !u {
			continue
		}
		fmt.Fprintf(&b, `, d%[1]d AS (
  DELETE FROM walpin_store.txns_%[1]d x
  WHERE x.id = ANY($1::bigint[]) AND ($7::int[])[array_position($1::bigint[], x.id)] = %[1]d
    AND x.%[2]s ($2::text[])[array_position($1::bigint[], x.id)] AND x.%[3]s $4 RETURNING x.id, x.tenant, %[1]d AS part
)`, n, tenantIs, holderIs)
		all = append(all, fmt.Sprintf("SELECT * FROM d%d", n))
	}
	fmt.Fprintf(&b, `, d AS (
  %s
), m AS (
  SELECT b.tenant, max(b.lsn) AS lsn FROM b JOIN d ON d.id = b.id AND d.part = b.part AND d.tenant = b.tenant WHERE b.write GROUP BY b.tenant
), u AS (
  INSERT INTO walpin_store.prog_%d (tenant, owner, lsn, at)
  SELECT m.tenant, p.owner, m.lsn, $5 FROM m JOIN walpin_store.pins p ON p.tenant = m.tenant
)
SELECT id, part FROM d`, strings.Join(all, " UNION ALL "), to)
	return b.String()
}

// rotate empties the tables that are written next, if it is time to look. It
// is called by Release, so by the runner on every pass. A failure only means
// the tables are emptied later.
func (s *Store) rotate(ctx context.Context) {
	now := s.wall().UnixNano()
	last := s.rotated.Load()
	if now-last < int64(rotateEvery) || !s.rotated.CompareAndSwap(last, now) {
		return
	}
	next := (partAt(s.now().UnixNano()) + 1) % parts
	// Release's caller, the runner's pass, has no deadline of its own.
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	if err := s.empty(ctx, next); err != nil {
		s.rotateFails.Add(1)
		return
	}
	s.rotateOK.Store(now)
}

// empty folds prog_<n> into the pins and truncates it, and truncates txns_<n>
// if it holds no record. Each under ACCESS EXCLUSIVE on that one table, taken
// only if there is something to do, and given up after a moment rather than
// hold up the transactions that queue behind the request.
func (s *Store) empty(ctx context.Context, n int) error {
	var progBytes, txnsBytes int64
	var progErr error
	if err := s.pool.QueryRow(ctx, fmt.Sprintf(
		"SELECT pg_relation_size('walpin_store.prog_%[1]d'), pg_relation_size('walpin_store.txns_%[1]d')", n)).Scan(&progBytes, &txnsBytes); err != nil {
		return err
	}
	if progBytes > 0 {
		err := s.write(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, fmt.Sprintf(`SET LOCAL lock_timeout = '100ms';
LOCK TABLE walpin_store.prog_%[1]d IN ACCESS EXCLUSIVE MODE;
UPDATE walpin_store.pins p SET lsn = greatest(p.lsn, m.lsn), last_write = greatest(p.last_write, m.at)
  FROM (SELECT tenant, owner, max(lsn) AS lsn, max(at) AS at FROM walpin_store.prog_%[1]d GROUP BY tenant, owner) m
  WHERE p.tenant = m.tenant AND p.owner = m.owner AND (p.lsn < m.lsn OR p.last_write < m.at);
TRUNCATE walpin_store.prog_%[1]d`, n))
			return err
		})
		if err != nil {
			progErr = err // still try txns_<n>: its truncate is what resets its statistics
		}
	}
	if txnsBytes > 0 {
		err := s.write(ctx, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL lock_timeout = '100ms'; LOCK TABLE walpin_store.txns_%d IN ACCESS EXCLUSIVE MODE", n)); err != nil {
				return err
			}
			var left bool
			if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT EXISTS (SELECT 1 FROM walpin_store.txns_%d)", n)).Scan(&left); err != nil || left {
				return err // a long transaction's record: next time round
			}
			_, err := tx.Exec(ctx, fmt.Sprintf("TRUNCATE walpin_store.txns_%d", n))
			return err
		})
		if err != nil {
			return err
		}
	}
	return progErr
}

// writeRotateMetrics: only a store that has been asked to Release (a runner's)
// empties tables, so only it has something to say.
func (s *Store) writeRotateMetrics(w io.Writer) {
	if s.rotated.Load() == 0 {
		return
	}
	fmt.Fprintln(w, "# HELP walpin_store_rotation_age_seconds Time since this runner last emptied one of the pin store's rotating tables, or found nothing to empty. The tables are written for 30 s each in turn; if this grows past a few minutes they are not being emptied (a session holding a lock on them, or no privilege to truncate) and they grow.")
	fmt.Fprintln(w, "# TYPE walpin_store_rotation_age_seconds gauge")
	age := 0.0
	if ok := s.rotateOK.Load(); ok != 0 {
		age = time.Duration(s.wall().UnixNano() - ok).Seconds()
	} else {
		age = time.Duration(s.wall().UnixNano() - s.opened).Seconds()
	}
	fmt.Fprintf(w, "walpin_store_rotation_age_seconds %g\n", age)
	fmt.Fprintln(w, "# HELP walpin_store_rotation_failures_total Attempts to empty a rotating table that failed, most often because the lock was not free within 100 ms.")
	fmt.Fprintln(w, "# TYPE walpin_store_rotation_failures_total counter")
	fmt.Fprintf(w, "walpin_store_rotation_failures_total %d\n", s.rotateFails.Load())
}
