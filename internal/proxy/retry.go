package proxy

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apjapj/walpin/internal/pin"
)

// A transaction whose end could not be recorded leaves its in-flight record, and
// a live proxy's records are never reaped. So the proxy keeps trying.
type retrier struct {
	mu      sync.Mutex
	closed  bool
	stop    chan struct{}
	wg      sync.WaitGroup
	pending atomic.Int64
	// first and most are the first and longest waits between attempts.
	first, most time.Duration
}

func newRetrier() *retrier {
	return &retrier{stop: make(chan struct{}), first: 200 * time.Millisecond, most: 5 * time.Second}
}

// done says that there is nothing left to try: the call worked, or the record is
// gone already, because an earlier attempt got through or a reaper cleared it.
func done(err error) bool { return err == nil || errors.Is(err, pin.ErrUnknownToken) }

// add retries end until it is done or the retrier is closed.
func (r *retrier) add(timeout time.Duration, end func(context.Context) error, logf func(error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.wg.Add(1)
	r.pending.Add(1)
	go func() {
		defer r.wg.Done()
		defer r.pending.Add(-1)
		wait, last := r.first, false
		for {
			select {
			case <-time.After(wait):
			case <-r.stop:
				last = true // one more attempt before giving up
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			err := end(ctx)
			cancel()
			if done(err) {
				logf(nil)
				return
			}
			if last {
				logf(err)
				return
			}
			wait = min(2*wait, r.most)
		}
	}()
}

// close makes a last attempt at everything pending and waits for it.
func (r *retrier) close() {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		close(r.stop)
	}
	r.mu.Unlock()
	r.wg.Wait()
}
