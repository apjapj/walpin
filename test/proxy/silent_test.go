//go:build proxy

package proxy_test

import (
	"context"
	"fmt"
	"os"
	"runtime/pprof"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/proxy"
)

// silentBlue starts a proxy that reaches blue through a forwarder which can
// stop answering without closing anything: a cluster that is frozen or cut off
// by the network. Tenant "acme" is on blue and tenant "globex" on green.
func silentBlue(t *testing.T, e *env) (addr string, h *hangProxy, p *proxy.Proxy) {
	t.Helper()
	h = newHangProxy(t, "blue:5432")
	t.Cleanup(func() { h.set(false) })
	addr = e.startProxy(t, func(o *proxy.Options) {
		o.BlueDSN = fmt.Sprintf("host=127.0.0.1 port=%d user=postgres dbname=postgres sslmode=disable", h.port())
		o.Tenants = []string{"acme", "globex"}
		o.Preferred = func(tenant string) pin.Cluster {
			if tenant == "globex" {
				return pin.Green
			}
			return pin.Blue
		}
		o.ClusterTimeout = 500 * time.Millisecond
	})
	return addr, h, e.last
}

func silentClient(t *testing.T, e *env, addr, tenant string) *pgx.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	c, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres@%s/%s?sslmode=disable", addr, tenant))
	if err != nil {
		t.Fatalf("connect as %s: %v", tenant, err)
	}
	t.Cleanup(func() { c.Close(context.Background()) })
	return c
}

// write runs one write and says how long the client waited and what it got.
// The client itself gives up after limit, which closes its connection.
func silentWrite(e *env, c *pgx.Conn, key string, limit time.Duration) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(e.ctx, limit)
	defer cancel()
	began := time.Now()
	_, err := c.Exec(ctx, "INSERT INTO customers VALUES ($1, 'x') ON CONFLICT (tenant) DO UPDATE SET address = excluded.address", key)
	return time.Since(began), err
}

// A cluster that stops answering must cost the proxy's clients a bounded wait:
// a transaction for it fails within the limits the proxy has, a tenant on the
// other cluster is not held up at all, the proxy still stops, and it serves
// the cluster again once it answers.
func TestSilentClusterProxy(t *testing.T) {
	e := setup(t)
	addr, h, p := silentBlue(t, e)
	const limit = 20 * time.Second // the client's own patience: far more than the proxy needs

	blue, green := silentClient(t, e, addr, "acme"), silentClient(t, e, addr, "globex")
	for name, c := range map[string]*pgx.Conn{"acme": blue, "globex": green} {
		if d, err := silentWrite(e, c, "silent-"+name, limit); err != nil {
			t.Fatalf("%s before the silence: %v after %v", name, err, d)
		}
	}
	e.quiet(t)

	h.set(true)
	// The other cluster's tenant, on its open session and on a new one.
	for i := 0; i < 3; i++ {
		d, err := silentWrite(e, green, "silent-globex", limit)
		if err != nil || d > time.Second {
			t.Errorf("globex during blue's silence: %v after %v", err, d)
		}
	}
	green2 := silentClient(t, e, addr, "globex")
	if d, err := silentWrite(e, green2, "silent-globex", limit); err != nil || d > time.Second {
		t.Errorf("a new globex session during blue's silence: %v after %v", err, d)
	}

	// The silent cluster's tenant: on the session whose server connection is
	// pooled and now silent, then on a new session, which may need a new one.
	d, err := silentWrite(e, blue, "silent-acme", limit)
	t.Logf("acme on its open session: %v after %v", err, d.Round(10*time.Millisecond))
	if err == nil || d > 8*time.Second {
		t.Errorf("acme on its open session: want an error within 8s, got %v after %v", err, d)
	}
	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithTimeout(e.ctx, limit)
		began := time.Now()
		c, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres@%s/acme?sslmode=disable", addr))
		if err != nil {
			t.Errorf("login as acme during the silence: %v after %v", err, time.Since(began))
			cancel()
			continue
		}
		d, err := silentWrite(e, c, "silent-acme", limit)
		t.Logf("acme on new session %d: %v after %v", i, err, d.Round(10*time.Millisecond))
		if err == nil || d > 8*time.Second {
			t.Errorf("acme on a new session: want an error within 8s, got %v after %v", err, d)
		}
		c.Close(ctx)
		cancel()
	}
	// Green's tenant again, after blue's failures.
	if d, err := silentWrite(e, green, "silent-globex", limit); err != nil || d > time.Second {
		t.Errorf("globex after blue's failures: %v after %v", err, d)
	}

	// A second proxy cannot start against a silent cluster, and must say so
	// rather than wait for ever.
	began := time.Now()
	started := make(chan error, 1)
	go func() {
		p2, err := proxy.Start(e.ctx, proxy.Options{
			Store: e.store, GreenDSN: greenDSN, LSN: e.c, Guard: e.c, Listen: "127.0.0.1:0", Tenants: []string{"acme"},
			BlueDSN:        fmt.Sprintf("host=127.0.0.1 port=%d user=postgres dbname=postgres sslmode=disable", h.port()),
			Preferred:      func(string) pin.Cluster { return pin.Blue },
			ClusterTimeout: 500 * time.Millisecond, Logf: t.Logf,
		})
		if err == nil {
			p2.Close()
		}
		started <- err
	}()
	select {
	case err := <-started:
		t.Logf("a second proxy's start during the silence: %v after %v", err, time.Since(began).Round(10*time.Millisecond))
		if err == nil {
			t.Error("a second proxy started against a silent blue")
		}
	case <-time.After(10 * time.Second):
		t.Error("a second proxy's start had not returned after 10s of blue's silence")
	}

	// The cluster answers again: the same proxy serves its tenant.
	h.set(false)
	deadline := time.Now().Add(15 * time.Second)
	for {
		c, err := pgx.Connect(e.ctx, fmt.Sprintf("postgres://postgres@%s/acme?sslmode=disable", addr))
		if err == nil {
			_, err = silentWrite(e, c, "silent-acme", 5*time.Second)
			c.Close(e.ctx)
		}
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("acme not served 15s after blue answered again: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}

	// Silent again, with a transaction open on blue whose client then goes
	// away: once its clients have left, the proxy must still close. (Close
	// waits for the clients; the command stops waiting after -shutdown-timeout.)
	held := silentClient(t, e, addr, "acme")
	tx, err := held.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(e.ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	h.set(true)
	for _, c := range []*pgx.Conn{held, blue, green, green2} {
		c.PgConn().Conn().Close() // as a client that is killed, without a goodbye
	}
	closed := make(chan struct{})
	began = time.Now()
	go func() { p.Close(); close(closed) }()
	select {
	case <-closed:
		t.Logf("the proxy closed in %v after a transaction was left open on the silent cluster", time.Since(began).Round(10*time.Millisecond))
	case <-time.After(20 * time.Second):
		t.Error("the proxy had not closed 20s after its clients left a transaction open on a silent cluster")
		pprof.Lookup("goroutine").WriteTo(os.Stderr, 1)
	}
}
