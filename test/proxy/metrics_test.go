//go:build proxy

package proxy_test

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The runner reports what each replication slot holds back.
func TestRunnerSlotMetrics(t *testing.T) {
	e := setup(t)
	const addr = "127.0.0.1:16451"
	p := start(t, "run", "-store", e.path, "-blue", blueDSN, "-green", greenDSN, "-metrics-listen", addr)
	p.waitLog(t, e.ctx, "metrics on")
	for {
		var body []byte
		if res, err := http.Get("http://" + addr + "/metrics"); err == nil {
			body, _ = io.ReadAll(res.Body)
			res.Body.Close()
		}
		got := string(body)
		if strings.Contains(got, `walpin_slot_retained_bytes{owner="blue"} `) &&
			strings.Contains(got, `walpin_slot_retained_bytes{owner="green"} `) &&
			strings.Contains(got, `walpin_slot_active{owner="blue"} 1`) &&
			strings.Contains(got, `walpin_slot_lost{owner="blue"} 0`) {
			return
		}
		if e.ctx.Err() != nil {
			t.Fatalf("no slot metrics:\n%s", got)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
