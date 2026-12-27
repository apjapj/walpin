//go:build proxy

package proxy_test

import (
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// A client is answered before its server connection is back in the pool. One
// that sends its next statement at once must still be given that connection,
// not a second one: the first transaction on a server connection has no
// earlier count of WAL records and is counted as a write.
func TestSessionKeepsToOneServerConnection(t *testing.T) {
	e := setup(t)
	backends := func() int {
		n, err := strconv.Atoi(e.scalar("blue", "SELECT count(*)::text FROM pg_stat_activity WHERE backend_type = 'client backend'"))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	c := e.client(t, pgx.QueryExecModeSimpleProtocol)
	if _, err := c.Exec(e.ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	before := backends()
	const n = 300
	for range n {
		if _, err := c.Exec(e.ctx, "SELECT 1"); err != nil {
			t.Fatal(err)
		}
	}
	if after := backends(); after != before {
		t.Errorf("client backends on blue: %d before %d statements of one client, %d after", before, n, after)
	}
	e.quiet(t)
	var m strings.Builder
	e.last.WriteMetrics(&m)
	for _, line := range regexp.MustCompile(`(?m)^walpin_proxy_(transactions_total\{cluster="blue",kind="unknown"\}|return_wait_timeouts_total) .*$`).FindAllString(m.String(), -1) {
		t.Log(line)
		f := strings.Fields(line)
		got, _ := strconv.Atoi(f[len(f)-1])
		if strings.Contains(line, "unknown") && got > 1 || strings.Contains(line, "timeouts") && got > 0 {
			t.Errorf("%s: want at most one unknown transaction and no timeout", line)
		}
	}
}
