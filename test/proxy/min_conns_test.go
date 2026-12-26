//go:build proxy

package proxy_test

import (
	"strconv"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/proxy"
)

// With MinConns the proxy opens connections to both clusters at start, before
// any client has sent a transaction there.
func TestMinConnsOpenedAtStart(t *testing.T) {
	e := setup(t)
	const q = "SELECT count(*)::text FROM pg_stat_activity WHERE backend_type = 'client backend'"
	count := func(c pin.Cluster) int {
		n, err := strconv.Atoi(e.scalar(c, q))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := map[pin.Cluster]int{pin.Blue: count(pin.Blue), pin.Green: count(pin.Green)}
	const want = 6
	e.startProxy(t, func(o *proxy.Options) { o.MinConns = want })
	for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
		for deadline := time.Now().Add(15 * time.Second); count(c) < before[c]+want; time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: %d client backends, %d before the proxy started: want %d more", c, count(c), before[c], want)
			}
		}
	}
}
