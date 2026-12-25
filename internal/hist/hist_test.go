package hist

import (
	"strings"
	"testing"
	"time"
)

// Buckets are cumulative, a value on a bound counts in it, and one above every
// bound only in +Inf.
func TestHistogram(t *testing.T) {
	var h Histogram
	for _, d := range []time.Duration{time.Millisecond, 200 * time.Millisecond, time.Minute} {
		h.Add(d)
	}
	var b strings.Builder
	h.Write(&b, "x", "help")
	for _, want := range []string{"# TYPE x histogram", `x_bucket{le="0.001"} 1`, `x_bucket{le="0.1"} 1`, `x_bucket{le="0.25"} 2`,
		`x_bucket{le="5"} 2`, `x_bucket{le="+Inf"} 3`, "x_count 3", "x_sum 60.201"} {
		if !strings.Contains(b.String(), want+"\n") {
			t.Errorf("missing %q in:\n%s", want, b.String())
		}
	}
}

func TestSeriesWithLabelsAndOwnBounds(t *testing.T) {
	h := Histogram{Bounds: []float64{1, 10}}
	h.Add(3 * time.Second)
	var b strings.Builder
	h.Series(&b, "y", `phase="start"`)
	want := "y_bucket{phase=\"start\",le=\"1\"} 0\ny_bucket{phase=\"start\",le=\"10\"} 1\ny_bucket{phase=\"start\",le=\"+Inf\"} 1\ny_sum{phase=\"start\"} 3\ny_count{phase=\"start\"} 1\n"
	if b.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", b.String(), want)
	}
	// Nothing added yet: every line is still there, at zero.
	var empty Histogram
	b.Reset()
	empty.Series(&b, "z", "")
	if !strings.Contains(b.String(), "z_count 0\n") || !strings.Contains(b.String(), `z_bucket{le="+Inf"} 0`) {
		t.Errorf("empty histogram:\n%s", b.String())
	}
}
