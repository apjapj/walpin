package postgres

import (
	"strings"
	"testing"
	"time"
)

// Buckets are cumulative, a value on a bound counts in it, and one above every
// bound only in +Inf.
func TestHistogram(t *testing.T) {
	var h histogram
	for _, d := range []time.Duration{time.Millisecond, 200 * time.Millisecond, time.Minute} {
		h.add(d)
	}
	var b strings.Builder
	h.write(&b, "x", "help")
	for _, want := range []string{`x_bucket{le="0.001"} 1`, `x_bucket{le="0.1"} 1`, `x_bucket{le="0.25"} 2`,
		`x_bucket{le="5"} 2`, `x_bucket{le="+Inf"} 3`, "x_count 3", "x_sum 60.201"} {
		if !strings.Contains(b.String(), want+"\n") {
			t.Errorf("missing %q in:\n%s", want, b.String())
		}
	}
}
