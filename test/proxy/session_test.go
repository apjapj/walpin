//go:build proxy

package proxy_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/pin"
)

// What happens to session state through the proxy, as docs/proxy.md describes
// it: a change here must change the docs.
func TestSessionState(t *testing.T) {
	e := setup(t)
	connect := func() *pgx.Conn { return e.client(t, pgx.QueryExecModeSimpleProtocol) }
	a, b := connect(), connect()
	do := func(c *pgx.Conn, q string) {
		t.Helper()
		if _, err := c.Exec(e.ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	want := func(c *pgx.Conn, q, v string) {
		t.Helper()
		var got string
		if err := c.QueryRow(e.ctx, q).Scan(&got); err != nil || got != v {
			t.Fatalf("%s: %q %v, documented %q", q, got, err, v)
		}
	}
	var before string
	if err := a.QueryRow(e.ctx, "SHOW work_mem").Scan(&before); err != nil {
		t.Fatal(err)
	}
	do(a, "SET work_mem = '7MB'")
	want(a, "SHOW work_mem", before) // SET does not last past its transaction

	// A client keeps nothing past its transaction, so another cannot find it.
	missing := func(c *pgx.Conn, q string) {
		t.Helper()
		if _, err := c.Exec(e.ctx, q); err == nil || !strings.Contains(err.Error(), "does not exist") {
			t.Fatalf("%s: %v, want it gone", q, err)
		}
	}
	count := func(q string) {
		t.Helper()
		if got := e.scalar(pin.Blue, q); got != "0" {
			t.Fatalf("%s: %s", q, got)
		}
	}
	do(a, "CREATE TEMP TABLE scratch AS SELECT 'from a'::text AS v")
	missing(b, "SELECT v FROM scratch")
	b = connect() // a failed statement may end the session
	do(a, "PREPARE q AS SELECT 'from a'::text")
	missing(b, "EXECUTE q")
	b = connect()
	do(a, "SELECT pg_advisory_lock(42)")
	count("SELECT count(*)::text FROM pg_locks WHERE locktype = 'advisory' AND objid = 42")
	do(a, "BEGIN; DECLARE held CURSOR WITH HOLD FOR SELECT 1; COMMIT")
	missing(b, "FETCH held")
	b = connect()
	// Settings that would stop the clean-up are reset before it runs.
	do(a, "BEGIN; CREATE TEMP TABLE scratch2 (v int); SET default_transaction_read_only = on; COMMIT")
	missing(b, "SELECT v FROM scratch2")
	b = connect()

	// The wire protocol's prepared statements keep working.
	p := e.client(t, pgx.QueryExecModeCacheStatement)
	for range 3 {
		want(p, "SELECT 'again'::text", "again")
		do(b, "SELECT 1")
	}

	// What remains: wire-protocol prepared statements stay on the connection,
	// and any client can read their text there.
	var texts string
	const prepared = "SELECT coalesce(string_agg(statement, ' / '), '') FROM pg_prepared_statements"
	// The proxy may have more than one server connection by now. Each client
	// here keeps the one it is given, in an open transaction, so the next is
	// given another, until one is given the connection p used.
	time.Sleep(100 * time.Millisecond) // p's connection is returned in the background
	for try := 0; ; try++ {
		c := connect()
		do(c, "BEGIN")
		err := c.QueryRow(e.ctx, prepared).Scan(&texts)
		if err == nil && strings.Contains(texts, "'again'") {
			do(c, "ROLLBACK")
			break
		}
		if err != nil || try == 8 {
			t.Fatalf("another client's statement text: %q %v, documented as readable", texts, err)
		}
		defer c.Exec(e.ctx, "ROLLBACK")
	}

	// LISTEN is dropped with the transaction, so nothing arrives.
	l := connect()
	do(l, "LISTEN news")
	do(l, "NOTIFY news")
	ctx, cancel := context.WithTimeout(e.ctx, time.Second)
	defer cancel()
	if n, err := l.WaitForNotification(ctx); err == nil {
		t.Fatalf("a notification arrived: %+v", n)
	}
}
