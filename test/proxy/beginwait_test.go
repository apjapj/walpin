//go:build proxy

package proxy_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/proxy"
)

// flakyStore fails the next Begin calls, as a pin store does while it fails
// over or its disk stalls.
type flakyStore struct {
	pin.Store
	failures atomic.Int32
}

func (f *flakyStore) Begin(ctx context.Context, tenant string, preferred pin.Cluster) (pin.Cluster, pin.Token, error) {
	if f.failures.Add(-1) >= 0 {
		return "", 0, errors.New("pin store unavailable (test)")
	}
	return f.Store.Begin(ctx, tenant, preferred)
}

// A transaction that cannot start is retried for -begin-wait, so a short
// failure of the pin store does not end the client's session. Past the wait, or
// with no wait, it does, because the library closes the session.
func TestBeginWait(t *testing.T) {
	e := setup(t)
	var mu sync.Mutex
	var logs []string
	start := func(wait time.Duration) (*flakyStore, string) {
		f := &flakyStore{Store: e.store}
		addr := e.startProxy(t, func(o *proxy.Options) {
			o.Store = f
			o.BeginWait = wait
			o.Logf = func(format string, args ...any) {
				mu.Lock()
				defer mu.Unlock()
				logs = append(logs, format)
			}
		})
		return f, addr
	}
	connect := func(addr string) *pgx.Conn {
		t.Helper()
		c, err := pgx.Connect(e.ctx, "postgres://postgres@"+addr+"/acme?sslmode=disable")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close(e.ctx) })
		return c
	}
	one := func(c *pgx.Conn) error {
		var n int
		return c.QueryRow(e.ctx, "SELECT 1").Scan(&n)
	}

	t.Run("a short failure passes unnoticed", func(t *testing.T) {
		f, addr := start(5 * time.Second)
		c := connect(addr)
		if err := one(c); err != nil {
			t.Fatal(err)
		}
		f.failures.Store(4)
		began := time.Now()
		if err := one(c); err != nil {
			t.Fatalf("the transaction failed: %v", err)
		}
		t.Logf("a transaction survived 4 failed Begins, taking %v", time.Since(began))
		if err := one(c); err != nil {
			t.Fatalf("the session is gone: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if !strings.Contains(strings.Join(logs, "\n"), "retrying for up to") {
			t.Errorf("no log line about the retries: %v", logs)
		}
	})

	t.Run("a failure that lasts ends the session after the wait", func(t *testing.T) {
		f, addr := start(400 * time.Millisecond)
		c := connect(addr)
		f.failures.Store(1 << 20)
		began := time.Now()
		err := one(c)
		var pgErr *pgconn.PgError
		if err == nil || proxy.RejectsBegin && (!errors.As(err, &pgErr) || pgErr.Code != "40001") {
			t.Fatalf("want an error, with the patched library SQLSTATE 40001, got %v", err)
		}
		if d := time.Since(began); d < 300*time.Millisecond || d > 5*time.Second {
			t.Fatalf("gave up after %v, want about 400ms", d)
		}
		f.failures.Store(0)
		err = one(c)
		if proxy.RejectsBegin {
			// With the patched library the session stays, and the error says to retry.
			if err != nil {
				t.Fatalf("the session ended: %v", err)
			}
			return
		}
		if err == nil {
			t.Fatal("the session survived a failed Begin: the library no longer closes it, so retrying can be dropped")
		}
	})

	t.Run("without a wait it fails at once", func(t *testing.T) {
		f, addr := start(0)
		c := connect(addr)
		f.failures.Store(1)
		if err := one(c); err == nil {
			t.Fatal("no error")
		}
	})
}
