package postgres

import (
	"context"
	"fmt"
	"io"
	"log"
	"sync/atomic"
	"time"
)

// DefaultMaxClockSkew is how far this host's clock may differ from the store
// server's before Open refuses.
const DefaultMaxClockSkew = 2 * time.Second

// WithMaxClockSkew sets how far this host's clock may be from the store
// server's. The store keeps leases, drain deadlines and hold times as each
// caller's own clock reads them, so hosts that share a store must agree on the
// time: a proxy whose clock is behind looks dead to the runner, and one that is
// ahead ends another's drain early. Open refuses a difference beyond d; later
// every heartbeat measures it again and a difference beyond d is logged, at
// most once a minute. Zero turns the check off. Negative values are ignored.
// The check is skipped when Open was given its own clock.
func WithMaxClockSkew(d time.Duration) Option {
	return func(s *Store) {
		if d >= 0 {
			s.maxSkew = d
		}
	}
}

// serverClock is the store server's wall clock in nanoseconds.
const serverClock = "(extract(epoch FROM clock_timestamp()) * 1000000000)::bigint"

// clock holds the last comparison with the server's clock.
type clock struct {
	skew    atomic.Int64 // nanoseconds this host is ahead of the server
	within  atomic.Int64 // how exact that is: half the round trip
	at      atomic.Int64 // when it was measured, zero if never
	lastLog atomic.Int64
}

// record notes one reading: the server said server between local times t0 and
// t1. It returns how far this host is ahead and how exact that is.
func (c *clock) record(t0, t1 time.Time, server int64) (skew, within time.Duration) {
	within = t1.Sub(t0) / 2
	skew = t0.Add(within).Sub(time.Unix(0, server))
	c.skew.Store(int64(skew))
	c.within.Store(int64(within))
	c.at.Store(t1.UnixNano())
	return skew, within
}

// beyond reports whether the difference is certainly larger than max: the
// measurement cannot place the server's reading more exactly than within.
func beyond(skew, within, max time.Duration) bool {
	if skew < 0 {
		skew = -skew
	}
	return max > 0 && skew-within > max
}

func skewError(skew, within, max time.Duration) error {
	dir := "ahead of"
	if skew < 0 {
		dir, skew = "behind", -skew
	}
	return fmt.Errorf("pin store: this host's clock is %v %s the store server's (measured to within %v), more than -store-max-clock-skew %v; synchronise the clocks",
		skew.Round(time.Millisecond), dir, within.Round(time.Millisecond), max)
}

// checkClock compares the clocks once, at Open.
func (s *Store) checkClock(ctx context.Context) error {
	if !s.wallClock || s.maxSkew == 0 {
		return nil
	}
	var server int64
	t0 := s.wall()
	if err := s.pool.QueryRow(ctx, "SELECT "+serverClock).Scan(&server); err != nil {
		return fmt.Errorf("pin store: reading the server's clock: %w", err)
	}
	skew, within := s.clock.record(t0, s.wall(), server)
	if beyond(skew, within, s.maxSkew) {
		return skewError(skew, within, s.maxSkew)
	}
	return nil
}

// noteClock records a heartbeat's reading and logs a difference that is too large.
func (s *Store) noteClock(t0, t1 time.Time, server int64) {
	if !s.wallClock {
		return
	}
	skew, within := s.clock.record(t0, t1, server)
	if !beyond(skew, within, s.maxSkew) {
		return
	}
	last := s.clock.lastLog.Load()
	if t1.UnixNano()-last >= int64(time.Minute) && s.clock.lastLog.CompareAndSwap(last, t1.UnixNano()) {
		log.Print(skewError(skew, within, s.maxSkew))
	}
}

// ClockSkew returns how far this host's clock was ahead of the store server's
// when last measured (negative: behind), how exact that is, and whether it has
// been measured at all.
func (s *Store) ClockSkew() (skew, within time.Duration, ok bool) {
	return time.Duration(s.clock.skew.Load()), time.Duration(s.clock.within.Load()), s.clock.at.Load() != 0
}

func (s *Store) writeClockMetrics(w io.Writer) {
	skew, _, ok := s.ClockSkew()
	if !ok {
		return
	}
	fmt.Fprintln(w, "# HELP walpin_store_clock_skew_seconds This host's clock minus the pin store server's, at the last heartbeat. Hosts sharing a store must agree on the time.")
	fmt.Fprintln(w, "# TYPE walpin_store_clock_skew_seconds gauge")
	fmt.Fprintf(w, "walpin_store_clock_skew_seconds %g\n", skew.Seconds())
}

func (s *Store) writeBatchMetrics(w io.Writer) {
	fmt.Fprintln(w, "# HELP walpin_store_batches_total Batches of calls written to the pin store, by kind; size=\"many\" had more than one call.")
	fmt.Fprintln(w, "# TYPE walpin_store_batches_total counter")
	fmt.Fprintln(w, "# HELP walpin_store_batched_calls_total Calls that went to the pin store in those batches.")
	fmt.Fprintln(w, "# TYPE walpin_store_batched_calls_total counter")
	one := func(kind string, batches, multi, calls int64) {
		fmt.Fprintf(w, "walpin_store_batches_total{kind=%q,size=\"one\"} %d\nwalpin_store_batches_total{kind=%q,size=\"many\"} %d\nwalpin_store_batched_calls_total{kind=%q} %d\n",
			kind, batches-multi, kind, multi, kind, calls)
	}
	if q := s.begins; q != nil {
		one("begin", q.batches.Load(), q.multi.Load(), q.calls.Load())
	}
	if q := s.completes; q != nil {
		one("complete", q.batches.Load(), q.multi.Load(), q.calls.Load())
	}
}

func (s *Store) writeBeginWaitMetrics(w io.Writer) {
	if s.begins == nil {
		return
	}
	fmt.Fprintln(w, "# HELP walpin_store_begin_lock_waits_total Transaction starts in a batch whose tenant's lock was not free, because a drain or a release had it or was waiting for it; each was then written on its own.")
	fmt.Fprintln(w, "# TYPE walpin_store_begin_lock_waits_total counter")
	fmt.Fprintf(w, "walpin_store_begin_lock_waits_total %d\n", s.beginWaits.Load())
	s.beginWaited.Write(w, "walpin_store_begin_lock_wait_seconds", "How long those starts then took, waiting for the lock included.")
}
