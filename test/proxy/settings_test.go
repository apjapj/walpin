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

	_, err := connect(strict, "&search_path=pg_catalog")
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "0A000" || !strings.Contains(pgErr.Message, `"search_path"`) {
		t.Fatalf("want a refusal naming search_path, got %v", err)
	}
	t.Logf("refused: %s", pgErr.Message)

	c, err := connect(lax, "&search_path=pg_catalog")
	if err != nil {
		t.Fatalf("with settings allowed: %v", err)
	}
	c.Close(e.ctx)
	if !logged("search_path", "not applied") {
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
		"SET SESSION CHARACTERISTICS AS TRANSACTION ISOLATION LEVEL SERIALIZABLE",
	} {
		if _, err := c.Exec(e.ctx, q, pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Fatal(err)
		}
	}
	for end := time.Now().Add(5 * time.Second); !logged("default_transaction_isolation", "has been reset"); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no warning for the session setting: %s", seen())
		}
	}
	if logged("work_mem") || logged(`"transaction_isolation"`) {
		t.Fatalf("a setting made for one transaction was reported: %s", seen())
	}
}
