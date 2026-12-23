//go:build proxy

package proxy_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/apjapj/walpin/internal/proxy"
)

// codeOf is the SQLSTATE of a refused connection, or the error's text.
func codeOf(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code + " " + pe.Message
	}
	if err == nil {
		return "no error"
	}
	return "not a server error: " + err.Error()
}

// A draining proxy refuses new logins with a reason, keeps the clients it has,
// and counts down to none.
func TestDrain(t *testing.T) {
	e := setup(t)
	p := e.last
	stays := e.client(t, pgx.QueryExecModeSimpleProtocol)
	if p.Busy() != 1 || p.Draining() {
		t.Fatalf("before: busy %d draining %v", p.Busy(), p.Draining())
	}
	p.Drain()
	_, err := pgx.Connect(e.ctx, "postgres://postgres@"+e.addr+"/acme?sslmode=disable")
	if got := codeOf(err); !strings.HasPrefix(got, "57P03 ") || !strings.Contains(got, "draining") {
		t.Fatalf("a login while draining: want 57P03 and the word draining, got %s", got)
	}
	t.Logf("new login refused: %s", codeOf(err))
	// The client that was in keeps working, transaction after transaction.
	for i := 0; i < 3; i++ {
		var one int
		if err := stays.QueryRow(e.ctx, "SELECT 1").Scan(&one); err != nil {
			t.Fatalf("the client already logged in was cut off: %v", err)
		}
	}
	if p.Busy() != 1 {
		t.Fatalf("one client is still in, Busy says %d", p.Busy())
	}
	var m bytes.Buffer
	p.WriteMetrics(&m)
	for _, want := range []string{"walpin_proxy_draining 1", "walpin_proxy_drain_refused_logins_total 1", "walpin_proxy_client_connections 1"} {
		if !strings.Contains(m.String(), want) {
			t.Fatalf("metrics lack %q:\n%s", want, m.String())
		}
	}
	stays.Close(context.Background())
	deadline := time.Now().Add(10 * time.Second)
	for p.Busy() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the client left, Busy still says %d", p.Busy())
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Log("the client that was logged in kept working; after it left the proxy counted none")
}

// A refused login tells the client why, in PostgreSQL's own terms, instead of
// "could not establish connection".
func TestRefusedLoginSaysWhy(t *testing.T) {
	e := setup(t)
	// Without an auth file: any user but the proxy's own.
	_, err := pgx.Connect(e.ctx, "postgres://someone@"+e.addr+"/acme?sslmode=disable")
	if got := codeOf(err); !strings.HasPrefix(got, "28000 ") || !strings.Contains(got, `"someone"`) {
		t.Fatalf("another user without an auth file: want 28000 naming the user, got %s", got)
	}
	t.Logf("without an auth file: %s", codeOf(err))
	if strings.Contains(codeOf(err), "postgres") {
		t.Fatalf("the refusal names the accepted user: %s", codeOf(err))
	}
	users, err := proxy.ParseAuthFile(strings.NewReader("\"app\" \"correct horse\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	addr := e.startProxy(t, func(o *proxy.Options) { o.Users = users })
	var texts []string
	for _, c := range []struct{ user, password string }{{"app", "wrong"}, {"nobody", "correct horse"}} {
		_, err := pgx.Connect(e.ctx, dsn(c.user, c.password, addr, "acme", "disable", ""))
		got := codeOf(err)
		if !strings.HasPrefix(got, "28P01 password authentication failed for user ") {
			t.Fatalf("%s: want 28P01 password authentication failed, got %s", c.user, got)
		}
		t.Logf("with an auth file, user %s: %s", c.user, got)
		texts = append(texts, strings.ReplaceAll(got, c.user, "X"))
	}
	if texts[0] != texts[1] {
		t.Fatalf("a wrong password and an unknown user must read the same:\n%s\n%s", texts[0], texts[1])
	}
	if c, err := pgx.Connect(e.ctx, dsn("app", "correct horse", addr, "acme", "disable", "")); err != nil {
		t.Fatalf("the right password: %v", err)
	} else {
		c.Close(e.ctx)
	}
}
