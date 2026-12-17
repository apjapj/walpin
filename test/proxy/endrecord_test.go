//go:build proxy

package proxy_test

import (
	"context"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/proxy"
	"github.com/apjapj/walpin/internal/runner"
)

// slowEnd holds back the store's record of a transaction's end until released.
type slowEnd struct {
	pin.Store
	gate chan struct{}
}

func (s *slowEnd) Complete(ctx context.Context, tenant string, t pin.Token, lsn pin.LSN) error {
	select {
	case <-s.gate:
	case <-ctx.Done():
		return ctx.Err()
	}
	return s.Store.Complete(ctx, tenant, t, lsn)
}

// The proxy answers COMMIT before the store records the end. Until it has, the
// transaction's record keeps the tenant pinned, whatever replication has done,
// so the runner releases nothing and a read cannot go to the other cluster.
func TestAnswerBeforeEndRecorded(t *testing.T) {
	e := setup(t)
	slow := &slowEnd{Store: e.store, gate: make(chan struct{})}
	addr := e.startProxy(t, func(o *proxy.Options) { o.Store = slow })
	c := connectWhenUp(t, e, addr, "acme")
	// Warm up so the connection's next answer is a real one, then settle.
	released := false
	defer func() {
		if !released {
			close(slow.gate)
		}
	}()
	resume := e.stall(t, pin.Green, "from_blue")
	defer resume()
	if _, err := c.Exec(e.ctx, "INSERT INTO customers VALUES ('late', 'x') ON CONFLICT (tenant) DO UPDATE SET address = 'x'"); err != nil {
		t.Fatal(err) // answered although the end is not recorded
	}
	snap, err := e.store.Snapshot(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Pins) != 1 || snap.Pins[0].InFlight != 1 {
		t.Fatalf("the client was answered, so the end should still be pending: %+v", snap.Pins)
	}
	// Replication catches up, so only the record of the end holds the pin.
	resume()
	pass := func() runner.Result {
		return runner.Pass(e.ctx, runner.Config{Store: e.store, Positions: e.c, Fencer: e.c})
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if r := pass(); r.Released != 0 {
			t.Fatalf("released a pin whose transaction's end is not recorded: %+v", r)
		}
		time.Sleep(200 * time.Millisecond)
	}
	close(slow.gate)
	released = true
	e.quiet(t)
	for {
		if r := pass(); r.Released == 1 {
			break
		}
		if e.ctx.Err() != nil {
			t.Fatal("never released after the end was recorded")
		}
		time.Sleep(200 * time.Millisecond)
	}
	var n int
	if err := c.QueryRow(e.ctx, "SELECT count(*) FROM customers WHERE tenant = 'late'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("read after release: %d, %v", n, err)
	}
}
