//go:build proxy

package proxy_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/apjapj/walpin/internal/proxy"
)

// Settings that would not take effect are refused at login, or reported.
func TestClientSettings(t *testing.T) {
	e := setup(t)
	var mu sync.Mutex
	var logs []string
	logged := func(parts ...string) bool {
		mu.Lock()
		defer mu.Unlock()
	next:
		for _, l := range logs {
			for _, p := range parts {
				if !strings.Contains(l, p) {
					continue next
				}
			}
			return true
		}
		return false
	}
	seen := func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(logs, "\n")
	}
	start := func(allow bool) string {
		return e.startProxy(t, func(o *proxy.Options) {
			o.AllowIgnoredSettings = allow
			o.Logf = func(f string, a ...any) {
				mu.Lock()
				defer mu.Unlock()
				logs = append(logs, fmt.Sprintf(f, a...))
			}
		})
	}
	connect := func(addr, query string) (*pgx.Conn, error) {
		return pgx.Connect(e.ctx, fmt.Sprintf("postgres://postgres@%s/acme?sslmode=disable%s", addr, query))
	}
	strict, lax := start(false), start(true)

	_, err := connect(strict, "&work_mem=1MB")
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "0A000" || !strings.Contains(pgErr.Message, `"work_mem"`) {
		t.Fatalf("want a refusal naming work_mem, got %v", err)
	}
	t.Logf("refused: %s", pgErr.Message)

	c, err := connect(lax, "&work_mem=1MB")
	if err != nil {
		t.Fatalf("with settings allowed: %v", err)
	}
	c.Close(e.ctx)
	if !logged("work_mem", "not applied") {
		t.Fatalf("no warning for the allowed setting: %s", seen())
	}

	c, err = connect(strict, "&application_name=app&timezone=Europe/Warsaw")
	if err != nil {
		t.Fatalf("settings that are accepted: %v", err)
	}
	defer c.Close(e.ctx)
	if !logged("timezone", "differs") {
		t.Fatalf("no warning for the time zone: %s", seen())
	}

	for _, q := range []string{
		"BEGIN; SET LOCAL work_mem = '5MB'; COMMIT",
		"BEGIN; SET TRANSACTION ISOLATION LEVEL SERIALIZABLE; SELECT 1; COMMIT",
		"SET SESSION work_mem = '6MB'",
	} {
		if _, err := c.Exec(e.ctx, q, pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Fatal(err)
		}
	}
	for end := time.Now().Add(5 * time.Second); !logged("work_mem", "has been reset"); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no warning for the session setting: %s", seen())
		}
	}
	if logged(`"transaction_isolation"`) || logged("5MB") {
		t.Fatalf("a setting made for one transaction was reported: %s", seen())
	}
}

// What a client asks for at login, and changes later, is in force inside each
// of its transactions, and the next client of the same connection does not
// inherit it.
func TestClientSettingsApplied(t *testing.T) {
	e := setup(t)
	addr := e.startProxy(t, nil)
	connect := func(query string) *pgx.Conn {
		t.Helper()
		c, err := pgx.Connect(e.ctx, fmt.Sprintf("postgres://postgres@%s/acme?sslmode=disable%s", addr, query))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close(e.ctx) })
		return c
	}
	show := func(c pgx.Tx, name string) string {
		t.Helper()
		var v string
		if err := c.QueryRow(e.ctx, "SHOW "+name).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	inTx := func(c *pgx.Conn, want map[string]string) {
		t.Helper()
		tx, err := c.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(e.ctx)
		for name, w := range want {
			if got := show(tx, name); got != w {
				t.Fatalf("%s: got %q, want %q", name, got, w)
			}
		}
	}
	c := connect("&search_path=pg_catalog&statement_timeout=1234&default_transaction_isolation=serializable" +
		"&lock_timeout=2s&idle_in_transaction_session_timeout=60s&default_transaction_read_only=on&application_name=settingstest")
	for i := 0; i < 3; i++ {
		inTx(c, map[string]string{"search_path": "pg_catalog", "statement_timeout": "1234ms", "transaction_isolation": "serializable",
			"lock_timeout": "2s", "idle_in_transaction_session_timeout": "1min", "transaction_read_only": "on", "application_name": "settingstest"})
	}
	// options= carries the same.
	o := connect("&options=-c%20search_path%3Dpg_catalog%20-c%20statement_timeout%3D777")
	inTx(o, map[string]string{"search_path": "pg_catalog", "statement_timeout": "777ms"})

	// A change after login reaches later transactions; one made for a single
	// transaction does not.
	d := connect("")
	if _, err := d.Exec(e.ctx, "SET SESSION CHARACTERISTICS AS TRANSACTION ISOLATION LEVEL SERIALIZABLE", pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(e.ctx, "SET statement_timeout = '4321ms'", pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatal(err)
	}
	inTx(d, map[string]string{"transaction_isolation": "serializable", "statement_timeout": "4321ms"})
	if _, err := d.Exec(e.ctx, "BEGIN; SET LOCAL statement_timeout = '1s'; COMMIT", pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatal(err)
	}
	inTx(d, map[string]string{"statement_timeout": "4321ms"})
	if _, err := d.Exec(e.ctx, "RESET statement_timeout", pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatal(err)
	}
	inTx(d, map[string]string{"statement_timeout": "0", "transaction_isolation": "serializable"})

	// Another client of the same proxy is not affected by any of it.
	f := connect("")
	inTx(f, map[string]string{"transaction_isolation": "read committed", "statement_timeout": "0", "transaction_read_only": "off"})
	var sp string
	if err := f.QueryRow(e.ctx, "SHOW search_path").Scan(&sp); err != nil || sp == "pg_catalog" {
		t.Fatalf("search_path %q leaked to another client (%v)", sp, err)
	}

}
