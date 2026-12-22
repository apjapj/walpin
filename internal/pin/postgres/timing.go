package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// A call that takes longer than slowCall is counted, and reported in one line
// at most every slowReport.
const (
	slowCall   = time.Second
	slowReport = 10 * time.Second
)

type slowCalls struct {
	mu           sync.Mutex
	since        time.Time
	n            int
	waited, took time.Duration // of the slowest call since the last line
}

// add records a slow call and returns the line to log, or "" if it is too soon.
func (c *slowCalls) add(now time.Time, waited, took time.Duration) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
	if waited+took > c.waited+c.took {
		c.waited, c.took = waited, took
	}
	if now.Sub(c.since) < slowReport {
		return ""
	}
	line := fmt.Sprintf("pin store: %d calls over %v since the last report; the slowest waited %v for a connection, then ran %v",
		c.n, slowCall, c.waited.Round(time.Millisecond), c.took.Round(time.Millisecond))
	c.since, c.n, c.waited, c.took = now, 0, 0, 0
	return line
}

// buckets are the upper bounds, in seconds, of the call time histograms.
var buckets = [...]float64{0.001, 0.005, 0.025, 0.1, 0.25, 0.5, 1, 2.5, 5}

type histogram struct {
	mu     sync.Mutex
	counts [len(buckets) + 1]uint64 // the last is for longer than every bound
	sum    float64
}

func (h *histogram) add(d time.Duration) {
	v := d.Seconds()
	i := 0
	for i < len(buckets) && v > buckets[i] {
		i++
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.counts[i]++
	h.sum += v
}

func (h *histogram) write(w io.Writer, name, help string) {
	h.mu.Lock()
	counts, sum := h.counts, h.sum
	h.mu.Unlock()
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", name, help, name)
	var n uint64
	for i, b := range buckets {
		n += counts[i]
		fmt.Fprintf(w, "%s_bucket{le=\"%g\"} %d\n", name, b, n)
	}
	n += counts[len(buckets)]
	fmt.Fprintf(w, "%s_bucket{le=\"+Inf\"} %d\n%s_sum %g\n%s_count %d\n", name, n, name, sum, name, n)
}

type callStats struct {
	waited, took histogram
	timeouts     atomic.Uint64
}

// WriteMetrics writes this process's own calls to the store in the Prometheus
// text format. The heartbeat, which has its own connection, is not among them.
func (s *Store) WriteMetrics(w io.Writer) {
	s.calls.waited.write(w, "walpin_store_call_wait_seconds", "Time a call to the pin store waited for a pooled connection.")
	s.calls.took.write(w, "walpin_store_call_run_seconds", "Time a call to the pin store ran once it had a connection.")
	fmt.Fprintln(w, "# HELP walpin_store_call_timeouts_total Calls to the pin store that ran out of -store-timeout or their caller's time.")
	fmt.Fprintln(w, "# TYPE walpin_store_call_timeouts_total counter")
	fmt.Fprintf(w, "walpin_store_call_timeouts_total %d\n", s.calls.timeouts.Load())
	st := s.pool.Stat()
	fmt.Fprintln(w, "# HELP walpin_store_connections Pooled connections to the pin store: in use, and the most there may be.")
	fmt.Fprintln(w, "# TYPE walpin_store_connections gauge")
	fmt.Fprintf(w, "walpin_store_connections{state=\"in_use\"} %d\nwalpin_store_connections{state=\"max\"} %d\n", st.AcquiredConns(), st.MaxConns())
	s.writeBatchMetrics(w)
	s.writeClockMetrics(w)
	s.writeHealthMetrics(w)
	s.writeRotateMetrics(w)
}

// timed runs f on a pooled connection within the store's timeout, telling apart
// the time spent waiting for the connection from the time f ran.
func (s *Store) timed(ctx context.Context, f func(context.Context, *pgxpool.Conn) error) error {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	start := time.Now()
	conn, err := s.pool.Acquire(ctx)
	waited := time.Since(start)
	if err == nil {
		err = f(ctx, conn)
		conn.Release()
	}
	took := time.Since(start) - waited
	s.calls.waited.add(waited)
	if conn != nil {
		s.calls.took.add(took)
	}
	if waited+took >= slowCall {
		if line := s.slow.add(time.Now(), waited, took); line != "" {
			st := s.pool.Stat()
			log.Printf("%s (%d of %d connections in use)", line, st.AcquiredConns(), st.MaxConns())
		}
	}
	err = wrap(err)
	if errors.Is(err, context.DeadlineExceeded) {
		s.calls.timeouts.Add(1)
		err = fmt.Errorf("%w (waited %v for one of %d connections, then ran %v)",
			err, waited.Round(time.Millisecond), s.pool.Stat().MaxConns(), took.Round(time.Millisecond))
	}
	return err
}
