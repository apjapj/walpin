//go:build proxy

package proxy_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/pin/sqlite"
	"github.com/apjapj/walpin/internal/proxy"
	"github.com/apjapj/walpin/internal/runner"
)

// epochStore is a store that claims to be a server of a chosen timeline.
type epochStore struct {
	*sqlite.Store
	timeline atomic.Int32
	system   string
}

func (s *epochStore) Epoch(context.Context) (pin.Epoch, error) {
	return pin.Epoch{System: s.system, Timeline: s.timeline.Load()}, nil
}

func (s *epochStore) BeginEpoch(ctx context.Context, tenant string, preferred pin.Cluster) (pin.Cluster, pin.Token, pin.Epoch, error) {
	owner, tok, err := s.Begin(ctx, tenant, preferred)
	e, _ := s.Epoch(ctx)
	return owner, tok, e, err
}

// An older pin store is refused once the runner has recorded a newer one, and a
// newer one runs only once recorded.
func TestStaleStoreIsRefused(t *testing.T) {
	e := setup(t)
	clear := func() {
		for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
			if _, err := e.pools[c].Exec(context.Background(), "DELETE FROM walpin.store"); err != nil {
				t.Fatal(err)
			}
		}
	}
	clear()
	t.Cleanup(clear)

	current := &epochStore{Store: e.store, system: "42"}
	current.timeline.Store(1)
	old := &epochStore{Store: e.store, system: "42"}
	old.timeline.Store(1)
	use := func(s pin.Store) func(*proxy.Options) {
		return func(o *proxy.Options) { o.Store = s }
	}
	// Two stores sharing a file must still be two proxies to the clusters, so
	// the old one gets its own handle.
	second, err := sqlite.Open(e.ctx, e.path, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { second.Close() })
	old.Store = second
	newAddr, oldAddr := e.startProxy(t, use(current)), e.startProxy(t, use(old))
	a := connectWhenUp(t, e, newAddr, "acme")
	b := connectWhenUp(t, e, oldAddr, "acme")
	pass := func(s pin.Store) runner.Result {
		return runner.Pass(e.ctx, runner.Config{Store: s, Positions: e.c, Fencer: e.c, Recorder: e.c})
	}

	// Nothing recorded yet: anything runs.
	if _, err := a.Exec(e.ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	if r := pass(current); r.Err != nil || r.Stale {
		t.Fatalf("first record: %+v", r)
	}
	open, err := b.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := open.Exec(e.ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}

	state := func(c pin.Cluster, timeline int32) string {
		r, err := e.c.StoreRecord(e.ctx, c, timeline)
		if err != nil {
			t.Fatal(err)
		}
		return r.State(pin.Epoch{System: "42", Timeline: timeline})
	}
	if s := state(pin.Blue, 1); s != "current" {
		t.Fatalf("state after the first record: %s", s)
	}
	if s := state(pin.Blue, 2); s != "waiting for older connections (1)" {
		t.Fatalf("state with an old transaction open: %s", s)
	}

	// Failover. Until the runner has recorded it, the new store runs nothing.
	current.timeline.Store(2)
	if _, err := a.Exec(e.ctx, "SELECT 1"); err == nil {
		t.Fatal("an unrecorded timeline ran")
	}
	// A transaction of the old timeline is still running, so recording waits.
	if r := pass(current); r.Err == nil || !strings.Contains(r.Err.Error(), "waiting for transactions") {
		t.Fatalf("did not wait for the old transaction: %+v", r)
	}
	a = connectWhenUp(t, e, newAddr, "acme")
	if _, err := a.Exec(e.ctx, "SELECT 1"); err == nil {
		t.Fatal("ran while an old transaction was still running")
	}
	if err := open.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	// Nor does it run before both clusters have each other's writes, which a
	// later pass finds.
	for r := pass(current); r.Err != nil; r = pass(current) {
		if e.ctx.Err() != nil || !r.Held {
			t.Fatalf("record after commit: %+v", r)
		}
		time.Sleep(200 * time.Millisecond)
	}
	a = connectWhenUp(t, e, newAddr, "acme")
	if _, err := a.Exec(e.ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}

	// The old store is now refused: its runner does nothing, its proxy runs
	// nothing.
	if r := pass(old); !r.Stale || !errors.Is(r.Err, pin.ErrStaleStore) {
		t.Fatalf("old runner: %+v", r)
	}
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	if _, err := b.Exec(ctx, "INSERT INTO customers VALUES ('stale', 'x')"); err == nil {
		t.Fatal("the old store's proxy wrote")
	}
	for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
		if n := e.scalar(c, "SELECT count(*)::text FROM customers WHERE tenant = 'stale'"); n != "0" {
			t.Fatalf("the refused write reached %s", c)
		}
	}
	other := &epochStore{Store: e.store, system: "43"}
	other.timeline.Store(9)
	if r := pass(other); !r.Stale {
		t.Fatalf("another system: %+v", r)
	}
	for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
		if n := e.scalar(c, "SELECT count(*)::text FROM pg_locks WHERE locktype = 'advisory' AND classid = 2002873457"); n != "0" {
			t.Fatalf("%s: %s timeline locks left", c, n)
		}
	}
}
