package proxy

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apjapj/walpin/internal/pin"
)

// sharedLSN reads a cluster's position once for every caller that is waiting,
// instead of once for each transaction that ends.
//
// The rule that keeps it correct: a caller only takes the result of a read
// that started after the caller asked. Its transaction has committed by then,
// so the position read is at or after the commit. A read already on its way
// when the caller arrives may have started before the commit and is never
// used for it; the caller waits for the next one, which starts as soon as the
// current one returns. At most one read is in flight for each cluster, so the
// reads also stop competing for connections.
type sharedLSN struct {
	src     LSNSource
	timeout time.Duration
	mu      sync.Mutex
	// cur is the read in flight, next the one that starts when it returns.
	cur, next [2]*lsnRead
	// reads and callers count the reads made and the calls they answered.
	reads, callers atomic.Uint64
}

type lsnRead struct {
	done chan struct{}
	lsn  pin.LSN
	err  error
}

func (s *sharedLSN) CurrentLSN(ctx context.Context, cluster pin.Cluster) (pin.LSN, error) {
	i := clusterIndex(cluster)
	s.mu.Lock()
	r := s.next[i]
	if r == nil {
		r = &lsnRead{done: make(chan struct{})}
		if s.cur[i] == nil {
			s.cur[i] = r
			go s.run(cluster, r)
		} else {
			s.next[i] = r
		}
	}
	s.mu.Unlock()
	s.callers.Add(1)
	select {
	case <-r.done:
		return r.lsn, r.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (s *sharedLSN) run(cluster pin.Cluster, r *lsnRead) {
	// Its own deadline: the read serves several callers, so no one caller's
	// context may cancel it.
	ctx, cancel := context.WithTimeout(context.Background(), s.timeout)
	r.lsn, r.err = s.src.CurrentLSN(ctx, cluster)
	cancel()
	s.reads.Add(1)
	close(r.done)
	i := clusterIndex(cluster)
	s.mu.Lock()
	s.cur[i] = s.next[i]
	s.next[i] = nil
	next := s.cur[i]
	s.mu.Unlock()
	if next != nil {
		go s.run(cluster, next)
	}
}
