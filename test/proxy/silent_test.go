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

// inFlight is the number of transactions the pin store counts as open for a tenant.
func inFlight(t *testing.T, e *env, tenant string) int {
	t.Helper()
	snap, err := e.store.Snapshot(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, pn := range snap.Pins {
		if pn.Tenant == tenant {
			return pn.InFlight
		}
	}
	return 0
}

// A cluster that goes silent while a client is inside a transaction on it. The
// client's next statement gets no answer, and the proxy sets no limit on a
// statement, so the client waits until it gives up itself. Once it has, the
// proxy must let go of the session and the cluster connection, whether the
// client cancelled its statement first (as most drivers do when their own
// limit passes) or just went away. When the cluster answers again the
// transaction's write and its in-flight record must be gone. (The test's
// reading of the cluster's position does not pass through the forwarder, so
// the record can go during the silence here.)
func TestSilentClusterMidTransaction(t *testing.T) {
	e := setup(t)
	addr, h, p := silentBlue(t, e)
	const patience = 3 * time.Second // the client's own limit for one statement

	for _, cancels := range []bool{true, false} {
		name := "the client cancels and leaves"
		if !cancels {
			name = "the client leaves without a word"
		}
		c := silentClient(t, e, addr, "acme")
		tx, err := c.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(e.ctx, "INSERT INTO customers VALUES ('silent-mid', 'x') ON CONFLICT (tenant) DO UPDATE SET address = excluded.address"); err != nil {
			t.Fatal(err)
		}
		if n := inFlight(t, e, "acme"); n != 1 || p.Busy() != 1 {
			t.Fatalf("%s: inside the transaction: %d in flight, %d session(s), want 1 and 1", name, n, p.Busy())
		}

		h.set(true)
		began := time.Now()
		if cancels {
			// pgx sends a cancel request and closes when the context ends.
			ctx, cancel := context.WithTimeout(e.ctx, patience)
			_, err = tx.Exec(ctx, "SELECT 1")
			cancel()
		} else {
			time.AfterFunc(patience, func() { c.PgConn().Conn().Close() })
			_, err = tx.Exec(e.ctx, "SELECT 1")
		}
		t.Logf("%s: its statement during the silence: %v after %v", name, err, time.Since(began).Round(10*time.Millisecond))
		if err == nil {
			t.Fatalf("%s: a statement was answered by a silent cluster", name)
		}
		c.PgConn().Conn().Close()

		left := time.Now()
		for p.Busy() != 0 {
			if time.Since(left) > 5*time.Second {
				t.Errorf("%s: its session is still there 5s after it left, during the silence", name)
				pprof.Lookup("goroutine").WriteTo(os.Stderr, 1)
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Logf("%s: session gone %v after it left; in flight for acme: %d", name, time.Since(left).Round(10*time.Millisecond), inFlight(t, e, "acme"))

		h.set(false)
		back := time.Now()
		for p.Busy() != 0 || inFlight(t, e, "acme") != 0 {
			if time.Since(back) > 15*time.Second {
				t.Fatalf("%s: 15s after blue answered again: %d session(s), %d in flight for acme", name, p.Busy(), inFlight(t, e, "acme"))
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Logf("%s: in-flight record gone %v after blue answered again", name, time.Since(back).Round(10*time.Millisecond))
		if got := e.scalar(pin.Blue, "SELECT count(*) FROM customers WHERE tenant = 'silent-mid'"); got != "0" {
			t.Errorf("%s: the abandoned transaction's row is on blue: count %s", name, got)
		}
		c2 := silentClient(t, e, addr, "acme")
		if d, err := silentWrite(e, c2, "silent-acme", 5*time.Second); err != nil {
			t.Errorf("%s: acme after blue answered again: %v after %v", name, err, d)
		}
		c2.Close(e.ctx)
		for p.Busy() != 0 {
			time.Sleep(50 * time.Millisecond)
		}
	}
}
