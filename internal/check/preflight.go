package check

import (
	"context"
	"fmt"
	"math/big"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/pin"
)

// The checks in this file look at what logical replication does not carry
// (docs/limits.md). They only read.

// maxListed caps how many findings of the same kind are printed.
const maxListed = 20

const systemSchemas = `('pg_catalog', 'information_schema', 'pg_toast', 'walpin')`

func rowsOf[T any](ctx context.Context, q Querier, sql string, args ...any) ([]T, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[T])
}

type collector struct {
	cl  pin.Cluster
	out []Result
}

func (c *collector) add(l Level, format string, args ...any) {
	c.out = append(c.out, Result{c.cl, l, fmt.Sprintf(format, args...)})
}

// Tables finds published tables that cannot replicate updates or deletes: no
// primary key and the default replica identity, or REPLICA IDENTITY NOTHING.
func Tables(ctx context.Context, cl pin.Cluster, q Querier) []Result {
	c := &collector{cl: cl}
	type row struct {
		Name  string
		Ident string
		HasPK bool
	}
	rs, err := rowsOf[row](ctx, q, `
		SELECT DISTINCT n.nspname || '.' || c.relname, c.relreplident::text,
		       EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisprimary)
		FROM pg_publication_tables pt
		JOIN pg_publication p ON p.pubname = pt.pubname AND (p.pubupdate OR p.pubdelete)
		JOIN pg_namespace n ON n.nspname = pt.schemaname
		JOIN pg_class c ON c.relnamespace = n.oid AND c.relname = pt.tablename
		WHERE pt.schemaname NOT IN `+systemSchemas+` ORDER BY 1`)
	if err != nil {
		c.add(Fail, "published tables: %v", err)
		return c.out
	}
	bad := 0
	for _, r := range rs {
		switch {
		case r.Ident == "n":
			bad++
			c.add(Fail, "published table %s has REPLICA IDENTITY NOTHING: updates and deletes fail", r.Name)
		case r.Ident == "d" && !r.HasPK:
			bad++
			c.add(Fail, "published table %s has no primary key or replica identity: updates and deletes fail (add a key, or ALTER TABLE ... REPLICA IDENTITY FULL)", r.Name)
		}
	}
	if bad == 0 && len(rs) > 0 {
		c.add(OK, "all %d published tables have a primary key or a replica identity", len(rs))
	}
	return c.out
}

// LargeObjects reports large objects, which logical replication does not
// carry, and oid columns that may refer to them.
func LargeObjects(ctx context.Context, cl pin.Cluster, q Querier) []Result {
	c := &collector{cl: cl}
	counts, err := rowsOf[struct{ N int64 }](ctx, q, "SELECT count(*) FROM pg_largeobject_metadata")
	if err != nil {
		c.add(Warn, "large objects: cannot read pg_largeobject_metadata: %v", err)
	} else if n := counts[0].N; n > 0 {
		c.add(Warn, "%d large objects present: logical replication does not carry them, so they would not follow a tenant", n)
	} else {
		c.add(OK, "no large objects")
	}
	cols, err := rowsOf[struct{ Name string }](ctx, q, `
		SELECT n.nspname || '.' || c.relname || '.' || a.attname
		FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE a.atttypid = 'oid'::regtype AND a.attnum > 0 AND NOT a.attisdropped
		  AND c.relkind IN ('r', 'p') AND n.nspname NOT IN `+systemSchemas+` ORDER BY 1`)
	if err != nil {
		c.add(Warn, "oid columns: %v", err)
		return c.out
	}
	for i, col := range cols {
		if i == maxListed {
			c.add(Warn, "and %d more oid columns", len(cols)-i)
			break
		}
		c.add(Warn, "column %s is of type oid: hint that it may refer to a large object, which would not replicate", col.Name)
	}
	return c.out
}

// SlotWAL reports the WAL that every replication slot holds back. warn and
// fail are byte thresholds; 0 turns that level off.
func SlotWAL(ctx context.Context, cl pin.Cluster, q Querier, warn, fail int64) []Result {
	c := &collector{cl: cl}
	type row struct {
		Name     string
		Active   bool
		Status   *string
		Retained *int64
	}
	rs, err := rowsOf[row](ctx, q, `
		SELECT slot_name::text, active, wal_status,
		       CASE WHEN restart_lsn IS NOT NULL THEN pg_wal_lsn_diff(
		         CASE WHEN pg_is_in_recovery() THEN pg_last_wal_receive_lsn() ELSE pg_current_wal_lsn() END,
		         restart_lsn)::bigint END
		FROM pg_replication_slots ORDER BY 1`)
	if err != nil {
		c.add(Warn, "cannot read WAL held by replication slots: %v", err)
		return c.out
	}
	for _, r := range rs {
		state := ""
		if !r.Active {
			state = ", slot not active"
		}
		switch {
		case r.Status != nil && *r.Status == "lost":
			c.add(Fail, "slot %q has lost required WAL (wal_status lost): its subscriber must be rebuilt", r.Name)
		case r.Retained == nil:
			c.add(Warn, "cannot read WAL retained by slot %q: it has no restart position (wal_status %s)", r.Name, deref(r.Status))
		case fail > 0 && *r.Retained > fail:
			c.add(Fail, "slot %q retains %s of WAL, above %s%s: the disk fills if the subscriber stays behind", r.Name, bytesString(*r.Retained), bytesString(fail), state)
		case warn > 0 && *r.Retained > warn:
			c.add(Warn, "slot %q retains %s of WAL, above %s%s: the disk fills if the subscriber stays behind", r.Name, bytesString(*r.Retained), bytesString(warn), state)
		default:
			c.add(OK, "slot %q retains %s of WAL%s", r.Name, bytesString(*r.Retained), state)
		}
	}
	return c.out
}

func deref(s *string) string {
	if s == nil {
		return "unknown"
	}
	return *s
}

func bytesString(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}

// OtherWriters lists client connections to this database from roles that are
// not allowed (the proxy, the runner, replication roles and any others named).
// Such sessions bypass the proxy, so their writes are not pinned.
func OtherWriters(ctx context.Context, cl pin.Cluster, q Querier, allowed []string) []Result {
	c := &collector{cl: cl}
	if allowed == nil {
		allowed = []string{}
	}
	seen, err := rowsOf[struct{ Can bool }](ctx, q,
		`SELECT pg_has_role(current_user, 'pg_read_all_stats', 'MEMBER') OR (SELECT rolsuper FROM pg_roles WHERE rolname = current_user)`)
	if err != nil {
		c.add(Warn, "connections: %v", err)
		return c.out
	}
	if !seen[0].Can {
		c.add(Warn, "cannot see other roles' connections (needs superuser or pg_read_all_stats): writers that bypass the proxy are not checked")
		return c.out
	}
	type row struct {
		Role  string
		N     int64
		Apps  string
		Addrs string
	}
	rs, err := rowsOf[row](ctx, q, `
		SELECT a.usename::text, count(*),
		       coalesce(string_agg(DISTINCT nullif(a.application_name, ''), ', '), ''),
		       coalesce(string_agg(DISTINCT coalesce(host(a.client_addr), 'local'), ', '), '')
		FROM pg_stat_activity a
		WHERE a.backend_type = 'client backend' AND a.pid <> pg_backend_pid()
		  AND a.datname = current_database() AND a.usename IS NOT NULL AND a.usename <> ALL($1)
		  AND NOT EXISTS (SELECT 1 FROM pg_roles r WHERE r.rolname = a.usename AND r.rolreplication)
		GROUP BY 1 ORDER BY 1`, allowed)
	if err != nil {
		c.add(Warn, "connections: %v", err)
		return c.out
	}
	for _, r := range rs {
		apps := ""
		if r.Apps != "" {
			apps = " (application_name " + r.Apps + ")"
		}
		c.add(Warn, "role %q has %d connections from %s%s: writers that bypass the proxy are not pinned (name allowed roles with -allow-role)", r.Role, r.N, r.Addrs, apps)
	}
	if len(rs) == 0 {
		c.add(OK, "no connections from roles other than the allowed ones")
	}
	return c.out
}

type seq struct {
	name                 string
	start, min, max, inc int64
	cycle                bool
	last                 *int64
}

func (s seq) up() bool { return s.inc > 0 }

// declared is the range of numbers the sequence may hand out.
func (s seq) declared() (lo, hi *big.Int) {
	if s.up() {
		return big.NewInt(s.start), big.NewInt(s.max)
	}
	return big.NewInt(s.min), big.NewInt(s.start)
}

// consumed is the range already handed out, or nil.
func (s seq) consumed() (lo, hi *big.Int) {
	if s.last == nil {
		return nil, nil
	}
	if s.up() {
		return big.NewInt(s.start), big.NewInt(*s.last)
	}
	return big.NewInt(*s.last), big.NewInt(s.start)
}

func (s seq) phase() int64 {
	v := s.start
	if s.last != nil {
		v = *s.last
	}
	m := v % s.inc
	if m < 0 {
		m += s.inc
	}
	return m
}

func (s seq) describe() string {
	last := "unused"
	if s.last != nil {
		last = fmt.Sprintf("last_value %d", *s.last)
	}
	return fmt.Sprintf("sequence %s: start %d, increment %d, %s, max %d", s.name, s.start, s.inc, last, s.max)
}

func intersects(alo, ahi, blo, bhi *big.Int) bool {
	return alo != nil && blo != nil && alo.Cmp(bhi) <= 0 && blo.Cmp(ahi) <= 0
}

// used returns how much of the declared range has been used, in percent.
func (s seq) used() int {
	if s.last == nil {
		return 0
	}
	lo, hi := s.declared()
	span := new(big.Int).Sub(hi, lo)
	if span.Sign() <= 0 {
		return 100
	}
	done := big.NewInt(*s.last)
	if s.up() {
		done.Sub(done, lo)
	} else {
		done.Sub(hi, done)
	}
	done.Mul(done, big.NewInt(100))
	return int(done.Div(done, span).Int64())
}

func readSequences(ctx context.Context, q Querier) (map[string]seq, []string, error) {
	type row struct {
		Name                 string
		Start, Min, Max, Inc int64
		Cycle                bool
		Last                 *int64
	}
	rs, err := rowsOf[row](ctx, q, `
		SELECT schemaname || '.' || sequencename, start_value, min_value, max_value, increment_by, cycle, last_value
		FROM pg_sequences WHERE schemaname NOT IN `+systemSchemas+` ORDER BY 1`)
	if err != nil {
		return nil, nil, err
	}
	m := map[string]seq{}
	var names []string
	for _, r := range rs {
		m[r.Name] = seq{r.Name, r.Start, r.Min, r.Max, r.Inc, r.Cycle, r.Last}
		names = append(names, r.Name)
	}
	return m, names, nil
}

// Sequences reports each cluster's sequence ranges and compares the two:
// logical replication does not carry sequences, so ranges that overlap hand out
// the same numbers on both sides.
func Sequences(ctx context.Context, blue, green Querier) []Result {
	bc, gc := &collector{cl: pin.Blue}, &collector{cl: pin.Green}
	both := &collector{cl: "both"}
	bs, bnames, err := readSequences(ctx, blue)
	if err != nil {
		bc.add(Warn, "sequences: %v", err)
	}
	gs, gnames, err := readSequences(ctx, green)
	if err != nil {
		gc.add(Warn, "sequences: %v", err)
	}
	if len(bc.out)+len(gc.out) > 0 {
		return append(bc.out, gc.out...)
	}
	if len(bnames)+len(gnames) == 0 {
		both.add(OK, "no sequences")
		return both.out
	}
	for _, side := range []struct {
		c     *collector
		m     map[string]seq
		names []string
		other map[string]seq
		label string
	}{{bc, bs, bnames, gs, "blue"}, {gc, gs, gnames, bs, "green"}} {
		for i, n := range side.names {
			if i == maxListed {
				side.c.add(Warn, "and %d more sequences not listed", len(side.names)-i)
				break
			}
			s := side.m[n]
			side.c.add(OK, "%s", s.describe())
			if s.cycle {
				side.c.add(Warn, "sequence %s on %s cycles: it reuses numbers when it reaches its limit", n, side.label)
			}
		}
		for _, n := range side.names {
			if _, ok := side.other[n]; !ok {
				side.c.add(Warn, "sequence %s is only on %s: the other cluster has no sequence of that name", n, side.label)
			}
		}
	}
	for _, n := range bnames {
		if g, ok := gs[n]; ok {
			compareSequence(both, bs[n], g)
		}
	}
	out := append(bc.out, gc.out...)
	return append(out, both.out...)
}

func compareSequence(c *collector, b, g seq) {
	n := b.name
	if b.inc == g.inc && b.inc != 1 && b.inc != -1 && b.phase() != g.phase() {
		c.add(OK, "sequence %s: interleaved (both step by %d, with different offsets)", n, b.inc)
		return
	}
	blo, bhi := b.declared()
	glo, ghi := g.declared()
	if intersects(blo, bhi, glo, ghi) {
		bclo, bchi := b.consumed()
		gclo, gchi := g.consumed()
		if intersects(bclo, bchi, glo, ghi) || intersects(gclo, gchi, blo, bhi) {
			c.add(Fail, "sequence %s: ranges overlap and one cluster has already used numbers inside the other's range (blue %s..%s, green %s..%s): the same value can be handed out on both sides; give each cluster its own range (ALTER SEQUENCE ... MAXVALUE / RESTART WITH)", n, blo, bhi, glo, ghi)
		} else {
			c.add(Warn, "sequence %s: declared ranges overlap (blue %s..%s, green %s..%s); no collision yet, but there will be one when either side reaches the other's range: set MAXVALUE on one and START on the other", n, blo, bhi, glo, ghi)
		}
		return
	}
	near := false
	for _, s := range []struct {
		s     seq
		label string
	}{{b, "blue"}, {g, "green"}} {
		if u := s.s.used(); u >= 80 {
			near = true
			c.add(Warn, "sequence %s on %s has used %d%% of its range: near the other cluster's range or its own limit", n, s.label, u)
		}
	}
	if !near {
		c.add(OK, "sequence %s: ranges do not overlap", n)
	}
}
