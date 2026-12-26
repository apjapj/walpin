//go:build proxy

package proxy_test

import (
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/pin"
)

// A server connection's backend is recorded on its first checkout, through
// walpin.enter. Later checkouts call walpin.reenter, which does not look the
// record up; the record stays, and a fence still refuses the proxy.
func TestBackendRecordedOnceThenReentered(t *testing.T) {
	e := setup(t)
	// Count calls of the guard's functions. The setting applies to connections
	// opened from now on, which the proxy's are.
	for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
		if _, err := e.pools[c].Exec(e.ctx, "ALTER ROLE postgres SET track_functions = 'pl'"); err != nil {
			t.Fatal(err)
		}
		c := c
		t.Cleanup(func() { e.pools[c].Exec(e.ctx, "ALTER ROLE postgres RESET track_functions") })
	}
	calls := func(name string) int {
		n, err := strconv.Atoi(e.scalar(pin.Blue, "SELECT coalesce(sum(calls), 0)::text FROM pg_stat_user_functions"+
			" WHERE schemaname = 'walpin' AND funcname = '"+name+"'"))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	enterBefore, againBefore := calls("enter"), calls("reenter")
	e.addr = e.startProxy(t, nil)
	c := e.client(t, pgx.QueryExecModeSimpleProtocol)
	const n = 40
	for i := 0; i < n; i++ {
		if _, err := c.Exec(e.ctx, "SELECT 1"); err != nil {
			t.Fatal(err)
		}
	}
	// Function counts reach the statistics a moment after a transaction ends.
	var entered, again int
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		entered, again = calls("enter")-enterBefore, calls("reenter")-againBefore
		if again >= n || time.Now().After(deadline) {
			break
		}
	}
	// enter itself calls reenter, and with a store that has timelines the call
	// with a timeline calls the one without: at most two calls of each name for
	// a first checkout. Every transaction calls reenter one way or the other.
	if again < n {
		t.Fatalf("walpin.reenter was called %d times in %d transactions", again, n)
	}
	if entered < 1 || entered > n/4 {
		t.Fatalf("walpin.enter was called %d times in %d transactions: want it on first checkouts only", entered, n)
	}
	const live = "SELECT count(*)::text FROM walpin.backends b JOIN pg_stat_activity a ON a.pid = b.pid AND a.backend_start = b.started"
	if e.scalar(pin.Blue, live) == "0" {
		t.Fatal("no live backend is recorded")
	}
	// A fenced proxy is refused on a connection that is already recorded.
	for _, cl := range []pin.Cluster{pin.Blue, pin.Green} {
		if _, err := e.pools[cl].Exec(e.ctx, "UPDATE walpin.holders SET fenced = true WHERE id = $1", string(e.store.Holder())); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Exec(e.ctx, "SELECT 1"); err == nil {
		t.Fatal("a fenced proxy ran a statement on a recorded connection")
	}
}
