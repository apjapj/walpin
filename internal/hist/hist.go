// Package hist holds a small histogram of durations that writes itself in the
// Prometheus text format.
package hist

import (
	"fmt"
	"io"
	"sync"
	"time"
)

// Default are the upper bounds, in seconds, of a Histogram made without its own.
var Default = []float64{0.001, 0.005, 0.025, 0.1, 0.25, 0.5, 1, 2.5, 5}

// Histogram counts durations by upper bound. The zero value uses Default.
type Histogram struct {
	// Bounds are the upper bounds in seconds, rising. Set them before the first Add.
	Bounds []float64

	mu     sync.Mutex
	counts []uint64 // one for each bound, then one for longer than every bound
	sum    float64
}

func (h *Histogram) bounds() []float64 {
	if h.Bounds == nil {
		return Default
	}
	return h.Bounds
}

// Add counts one duration. A value on a bound counts in it.
func (h *Histogram) Add(d time.Duration) {
	v := d.Seconds()
	b := h.bounds()
	i := 0
	for i < len(b) && v > b[i] {
		i++
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.counts == nil {
		h.counts = make([]uint64, len(b)+1)
	}
	h.counts[i]++
	h.sum += v
}

// Header writes the HELP and TYPE lines of a histogram.
func Header(w io.Writer, name, help string) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", name, help, name)
}

// Write writes the header and the series, without labels.
func (h *Histogram) Write(w io.Writer, name, help string) {
	Header(w, name, help)
	h.Series(w, name, "")
}

// Series writes the buckets, sum and count. labels, such as `phase="start"`,
// goes on every line; it may be empty.
func (h *Histogram) Series(w io.Writer, name, labels string) {
	b := h.bounds()
	h.mu.Lock()
	counts, sum := make([]uint64, len(b)+1), h.sum
	copy(counts, h.counts)
	h.mu.Unlock()
	sep, braces := "", ""
	if labels != "" {
		sep, braces = labels+",", "{"+labels+"}"
	}
	var n uint64
	for i, le := range b {
		n += counts[i]
		fmt.Fprintf(w, "%s_bucket{%sle=\"%g\"} %d\n", name, sep, le, n)
	}
	n += counts[len(b)]
	fmt.Fprintf(w, "%s_bucket{%sle=\"+Inf\"} %d\n%s_sum%s %g\n%s_count%s %d\n", name, sep, n, name, braces, sum, name, braces, n)
}
