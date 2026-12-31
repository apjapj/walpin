//go:build proxy

package proxy_test

import (
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/pin"
)

// A read-only transaction must not extend a pin; a write must, however it is
// written. released says whether the tenant's pin would go if the other
// cluster had confirmed nothing at all (position 0).
func released(t *testing.T, e *env) bool {
	t.Helper()
	n, err := e.store.Release(e.ctx, pin.Blue, 0)
	if err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func TestReadsDoNotPin(t *testing.T) {
	e := setup(t)
	var v int
	if err := e.pools[pin.Blue].QueryRow(e.ctx, "SELECT current_setting('server_version_num')::int").Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v < 180000 {
		t.Skip("the proxy tells reads from writes on PostgreSQL 18 and later only")
	}
	c := e.client(t, pgx.QueryExecModeSimpleProtocol)
	clear := func() {
		if _, err := e.store.Release(e.ctx, pin.Blue, ^pin.LSN(0)>>1); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := c.Exec(e.ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		e.quiet(t)
	}
	exec("DELETE FROM customers WHERE tenant = 'readpin'")

	// The first answer on a connection is always "wrote", so warm it up.
	for i := 0; i < 5; i++ {
		exec("SELECT count(*) FROM customers")
	}
	clear()
	for i := 0; i < 5; i++ {
		exec("SELECT count(*) FROM customers")
		if !released(t, e) {
			t.Fatalf("read %d extended the pin", i)
		}
		clear()
	}

	writes := map[string]string{
		"insert":             "INSERT INTO customers VALUES ('readpin', 'x') ON CONFLICT (tenant) DO UPDATE SET address = 'x'",
		"update":             "UPDATE customers SET address = 'y' WHERE tenant = 'readpin'",
		"delete":             "DELETE FROM customers WHERE tenant = 'readpin'",
		"hidden in a select": "WITH w AS (INSERT INTO customers VALUES ('readpin', 'z') ON CONFLICT (tenant) DO UPDATE SET address = 'z' RETURNING 1) SELECT count(*) FROM w",
	}
	for name, sql := range writes {
		// Each case starts from an existing row, so that no write is a no-op.
		if _, err := e.pools[pin.Blue].Exec(e.ctx, "INSERT INTO customers VALUES ('readpin', 'a') ON CONFLICT (tenant) DO UPDATE SET address = 'a'"); err != nil {
			t.Fatal(err)
		}
		clear()
		exec(sql)
		if released(t, e) {
			t.Fatalf("%s did not pin the tenant", name)
		}
		clear()
		// A read straight after a write is a read again.
		exec("SELECT count(*) FROM customers")
		if !released(t, e) {
			t.Fatalf("read after %s extended the pin", name)
		}
		clear()
	}

	// A transaction that reads, then writes, is a write.
	tx, err := c.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(e.ctx, "SELECT count(*) FROM customers"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(e.ctx, "INSERT INTO customers VALUES ('readpin', 'w') ON CONFLICT (tenant) DO UPDATE SET address = 'w'"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	if released(t, e) {
		t.Fatal("a transaction that wrote did not pin the tenant")
	}
}
