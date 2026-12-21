package check_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/check"
	"github.com/apjapj/walpin/internal/pin"
)

// These tests need the two dev clusters: run them through dev/run.sh. Each test
// works in its own database, dropped afterwards. Roles and slots are cluster
// wide, so the tests that make them remove them again.

var dbCounter atomic.Int32

func testDB(t *testing.T, host string) *pgx.Conn {
	t.Helper()
	if os.Getenv("WALPIN_DIRECT") == "" {
		t.Skip("WALPIN_DIRECT not set: run through dev/run.sh")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, "host="+host+" user=postgres dbname=postgres")
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("chk_%d_%d", os.Getpid(), dbCounter.Add(1))
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, "host="+host+" user=postgres dbname="+name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn.Close(ctx)
		admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		admin.Close(ctx)
	})
	return conn
}

func exec(t *testing.T, c *pgx.Conn, sql string) {
	t.Helper()
	if _, err := c.Exec(context.Background(), sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// has reports whether some result at the level contains every fragment.
func has(rs []check.Result, l check.Level, frags ...string) bool {
	for _, r := range rs {
		if r.Level != l {
			continue
		}
		ok := true
		for _, f := range frags {
			ok = ok && strings.Contains(r.Message, f)
		}
		if ok {
			return true
		}
	}
	return false
}

func dump(rs []check.Result) string {
	var b strings.Builder
	for _, r := range rs {
		fmt.Fprintf(&b, "  %s %s %s\n", r.Cluster, r.Level, r.Message)
	}
	return b.String()
}

func want(t *testing.T, rs []check.Result, l check.Level, frags ...string) {
	t.Helper()
	if !has(rs, l, frags...) {
		t.Errorf("no %s result containing %q in:\n%s", l, frags, dump(rs))
	}
}

func TestPublishedTablesNeedAKey(t *testing.T) {
	ctx := context.Background()
	c := testDB(t, "blue")
	exec(t, c, `CREATE TABLE keyed (id int PRIMARY KEY, v text);
		CREATE TABLE nokey (id int, v text);
		CREATE TABLE full_ident (id int); ALTER TABLE full_ident REPLICA IDENTITY FULL;
		CREATE TABLE idx_ident (id int NOT NULL); CREATE UNIQUE INDEX idx_ident_i ON idx_ident (id);
		ALTER TABLE idx_ident REPLICA IDENTITY USING INDEX idx_ident_i;
		CREATE TABLE nothing_ident (id int PRIMARY KEY); ALTER TABLE nothing_ident REPLICA IDENTITY NOTHING;
		CREATE TABLE unpublished (id int);
		CREATE PUBLICATION walpin FOR TABLE keyed, nokey, full_ident, idx_ident, nothing_ident`)
	rs := check.Tables(ctx, pin.Blue, c)
	want(t, rs, check.Fail, "public.nokey", "no primary key")
	want(t, rs, check.Fail, "public.nothing_ident", "REPLICA IDENTITY NOTHING")
	for _, ok := range []string{"public.keyed", "public.full_ident", "public.idx_ident", "unpublished"} {
		for _, r := range rs {
			if r.Level != check.OK && strings.Contains(r.Message, ok) {
				t.Errorf("%s should not be reported: %s", ok, r.Message)
			}
		}
	}
	// A key fixes it.
	exec(t, c, "ALTER TABLE nokey ADD PRIMARY KEY (id); ALTER TABLE nothing_ident REPLICA IDENTITY DEFAULT")
	if w := check.Worst(check.Tables(ctx, pin.Blue, c)); w != check.OK {
		t.Errorf("worst after fixing = %s", w)
	}
}

func TestLargeObjects(t *testing.T) {
	ctx := context.Background()
	c := testDB(t, "blue")
	exec(t, c, "CREATE TABLE docs (id int PRIMARY KEY, body oid)")
	rs := check.LargeObjects(ctx, pin.Blue, c)
	want(t, rs, check.Warn, "oid", "public.docs.body")
	if has(rs, check.Warn, "large objects") {
		t.Errorf("no large object yet:\n%s", dump(rs))
	}
	exec(t, c, "SELECT lo_create(0), lo_create(0)")
	rs = check.LargeObjects(ctx, pin.Blue, c)
	want(t, rs, check.Warn, "2 large objects")
	exec(t, c, "SELECT lo_unlink(oid) FROM pg_largeobject_metadata; DROP TABLE docs")
	if w := check.Worst(check.LargeObjects(ctx, pin.Blue, c)); w != check.OK {
		t.Errorf("clean database: worst = %s", w)
	}
}

func TestSequences(t *testing.T) {
	ctx := context.Background()
	b, g := testDB(t, "blue"), testDB(t, "green")
	for _, c := range []*pgx.Conn{b, g} {
		exec(t, c, "CREATE SEQUENCE orders_id")
	}
	exec(t, b, "CREATE SEQUENCE inter_id INCREMENT 2")
	exec(t, g, "CREATE SEQUENCE inter_id START 2 INCREMENT 2")
	exec(t, b, "SELECT nextval('orders_id'), nextval('orders_id')")
	exec(t, g, "SELECT nextval('orders_id')")

	// Both start at 1: the same numbers will be handed out on both sides.
	rs := check.Sequences(ctx, b, g)
	want(t, rs, check.Fail, "public.orders_id", "overlap")
	want(t, rs, check.OK, "public.inter_id", "interleave")
	want(t, rs, check.OK, "public.orders_id", "last_value 2")
	want(t, rs, check.OK, "public.orders_id", "last_value 1")

	// Disjoint ranges.
	exec(t, b, "ALTER SEQUENCE orders_id MAXVALUE 999999999")
	exec(t, g, "ALTER SEQUENCE orders_id START 1000000000 MINVALUE 1000000000 RESTART WITH 1000000000")
	rs = check.Sequences(ctx, b, g)
	if w := check.Worst(rs); w != check.OK {
		t.Errorf("disjoint ranges: worst = %s\n%s", w, dump(rs))
	}

	// Blue is nearly at the top of its range.
	exec(t, b, "SELECT setval('orders_id', 950000000)")
	rs = check.Sequences(ctx, b, g)
	want(t, rs, check.Warn, "public.orders_id", "blue", "95%")

	// Ranges that overlap, not yet used into: a warning.
	exec(t, b, "ALTER SEQUENCE orders_id MAXVALUE 2000000000; SELECT setval('orders_id', 10)")
	rs = check.Sequences(ctx, b, g)
	want(t, rs, check.Warn, "public.orders_id", "overlap")

	// A sequence that exists on one side only is reported as such.
	exec(t, b, "CREATE SEQUENCE only_blue")
	want(t, check.Sequences(ctx, b, g), check.Warn, "public.only_blue", "only on blue")
}

func TestReplicationSlotWAL(t *testing.T) {
	ctx := context.Background()
	c := testDB(t, "blue")
	exec(t, c, "CREATE TABLE w (id serial PRIMARY KEY, pad text)")
	var slot string
	if err := c.QueryRow(ctx, "SELECT slot_name FROM pg_create_logical_replication_slot('chk_wal_slot', 'pgoutput')").Scan(&slot); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c.Exec(ctx, "SELECT pg_drop_replication_slot('chk_wal_slot')")
	})
	exec(t, c, "INSERT INTO w (pad) SELECT repeat('x', 1000) FROM generate_series(1, 20000)")

	rs := check.SlotWAL(ctx, pin.Blue, c, 1<<30, 0)
	want(t, rs, check.OK, "chk_wal_slot", "retains")
	rs = check.SlotWAL(ctx, pin.Blue, c, 1<<20, 0)
	want(t, rs, check.Warn, "chk_wal_slot", "retains", "not active")
	rs = check.SlotWAL(ctx, pin.Blue, c, 1<<20, 4<<20)
	want(t, rs, check.Fail, "chk_wal_slot", "retains")

	// A slot with no restart position cannot be read.
	exec(t, c, "SELECT pg_drop_replication_slot('chk_wal_slot')")
	exec(t, c, "SELECT pg_create_physical_replication_slot('chk_wal_slot')")
	rs = check.SlotWAL(ctx, pin.Blue, c, 1<<20, 0)
	want(t, rs, check.Warn, "chk_wal_slot", "cannot read")
}

func TestOtherWriters(t *testing.T) {
	ctx := context.Background()
	c := testDB(t, "blue")
	exec(t, c, "CREATE ROLE chk_rogue LOGIN; CREATE ROLE chk_proxy LOGIN")
	t.Cleanup(func() {
		admin, err := pgx.Connect(ctx, "host=blue user=postgres dbname=postgres")
		if err == nil {
			admin.Exec(ctx, "DROP ROLE IF EXISTS chk_rogue")
			admin.Exec(ctx, "DROP ROLE IF EXISTS chk_proxy")
			admin.Close(ctx)
		}
	})
	var dbname string
	c.QueryRow(ctx, "SELECT current_database()").Scan(&dbname)
	open := func(role string) {
		cfg, err := pgx.ParseConfig("host=blue user=" + role + " dbname=" + dbname + " application_name=job-" + role)
		if err != nil {
			t.Fatal(err)
		}
		cn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cn.Close(ctx) })
	}
	open("chk_rogue")
	open("chk_proxy")
	time.Sleep(100 * time.Millisecond)

	rs := check.OtherWriters(ctx, pin.Blue, c, []string{"chk_proxy"})
	want(t, rs, check.Warn, "chk_rogue", "bypass the proxy", "job-chk_rogue")
	for _, r := range rs {
		if strings.Contains(r.Message, "chk_proxy") && r.Level != check.OK {
			t.Errorf("the proxy role is allowed: %s", r.Message)
		}
	}
	rs = check.OtherWriters(ctx, pin.Blue, c, []string{"chk_proxy", "chk_rogue"})
	if w := check.Worst(rs); w != check.OK {
		t.Errorf("both allowed: worst = %s\n%s", w, dump(rs))
	}
}

// A cluster with no standby has nothing to say about failover slots.
func TestFailoverSlotNoStandby(t *testing.T) {
	conn := testDB(t, "blue")
	if rs := check.FailoverSlot(context.Background(), pin.Blue, conn, "from_blue"); len(rs) != 0 {
		t.Fatalf("got %v, want no findings", rs)
	}
}

// A standby connection that is really a primary is reported, not trusted.
func TestStandbyReadyOnAPrimary(t *testing.T) {
	conn := testDB(t, "blue")
	rs := check.StandbyReady(context.Background(), pin.Blue, conn, "from_blue")
	if !has(rs, check.Warn, "not a standby") {
		t.Fatalf("got %v", rs)
	}
}

// The plan's SQL, applied to both clusters, leaves nothing for check to
// complain about, and the two sides then hand out different numbers.
func TestPlanSequences(t *testing.T) {
	ctx := context.Background()
	b, g := testDB(t, "blue"), testDB(t, "green")
	for _, c := range []*pgx.Conn{b, g} {
		exec(t, c, `CREATE SEQUENCE orders_id; CREATE SEQUENCE "Odd Name"; CREATE SEQUENCE fresh;
			CREATE TABLE items (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, v int);
			CREATE TABLE legacy (id serial PRIMARY KEY, v int);
			CREATE SEQUENCE by_ten INCREMENT 10; CREATE SEQUENCE round CYCLE MAXVALUE 100; CREATE SEQUENCE tiny MAXVALUE 50`)
	}
	exec(t, b, "CREATE SEQUENCE inter_id INCREMENT 2; CREATE SEQUENCE blue_only")
	exec(t, g, "CREATE SEQUENCE inter_id START 2 INCREMENT 2")
	exec(t, b, `SELECT setval('orders_id', 5000), nextval('"Odd Name"'); INSERT INTO items (v) SELECT generate_series(1, 30); INSERT INTO legacy (v) VALUES (1)`)
	exec(t, g, "SELECT setval('orders_id', 7001); INSERT INTO items (v) VALUES (1)")

	p, err := check.PlanSequences(ctx, b, g, 1000)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(p.Blue, "\n") + "\n--\n" + strings.Join(p.Green, "\n")
	for _, w := range []string{
		"ALTER SEQUENCE public.orders_id INCREMENT BY 2 START WITH 8003 RESTART;", // above green's 7001 plus 1000, odd
		"ALTER SEQUENCE public.orders_id INCREMENT BY 2 START WITH 8004 RESTART;",
		`ALTER SEQUENCE public."Odd Name" INCREMENT BY 2 START WITH 1003 RESTART;`,
		"ALTER SEQUENCE public.fresh INCREMENT BY 2 START WITH 1001 RESTART;",
		"ALTER SEQUENCE public.items_id_seq INCREMENT BY 2 START WITH 1031 RESTART;",
		"ALTER SEQUENCE public.legacy_id_seq INCREMENT BY 2 START WITH 1003 RESTART;",
	} {
		if !strings.Contains(all, w) {
			t.Errorf("missing %s in\n%s", w, all)
		}
	}
	if len(p.Blue) != 5 || len(p.Green) != 5 {
		t.Errorf("%d statements for blue, %d for green:\n%s", len(p.Blue), len(p.Green), all)
	}
	if strings.Join(p.Fine, ",") != "public.inter_id" {
		t.Errorf("fine: %v", p.Fine)
	}
	skipped := strings.Join(p.Skipped, "\n")
	for _, w := range []string{"public.blue_only: only on blue", "public.by_ten: steps by 10", "public.round: cycles", "public.tiny: no room"} {
		if !strings.Contains(skipped, w) {
			t.Errorf("missing %q in skipped:\n%s", w, skipped)
		}
	}

	for _, s := range p.Blue {
		exec(t, b, s)
	}
	for _, s := range p.Green {
		exec(t, g, s)
	}
	for _, r := range check.Sequences(ctx, b, g) {
		for _, n := range []string{"orders_id", "Odd Name", "fresh", "items_id_seq", "legacy_id_seq"} {
			if r.Level != check.OK && strings.Contains(r.Message, "sequence public."+n) {
				t.Errorf("after the plan: %s: %s", r.Level, r.Message)
			}
		}
	}
	// Different numbers from now on, also through the identity column.
	seen := map[int64]string{}
	for side, c := range map[string]*pgx.Conn{"blue": b, "green": g} {
		for range 50 {
			for _, q := range []string{"SELECT nextval('orders_id')", "INSERT INTO items (v) VALUES (2) RETURNING id + 1000000"} {
				var v int64
				if err := c.QueryRow(ctx, q).Scan(&v); err != nil {
					t.Fatal(err)
				}
				if other, dup := seen[v]; dup && other != side {
					t.Fatalf("%s: %d was handed out on both sides", q, v)
				}
				seen[v] = side
			}
		}
	}
	// A second plan has nothing left to do for them.
	p2, err := check.PlanSequences(ctx, b, g, 1000)
	if err != nil || len(p2.Blue) != 0 || len(p2.Fine) != 6 {
		t.Fatalf("second plan: %v %v fine %v", err, p2.Blue, p2.Fine)
	}
}
