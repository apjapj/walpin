package postgres

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/apjapj/walpin/internal/pin"
)

// DefaultCompleteFlushers is how many batches of Completes can be in the store
// at once. Batches never share a tenant, so they do not wait for each other. A
// store with a small pool gets fewer: see startBatchers.
const DefaultCompleteFlushers = 4

// DefaultBeginFlushers is the same for Begins. A Begin is on a client's path, so
// there are more of them: a Begin waits for a free flusher only when all are busy.
const DefaultBeginFlushers = 8

// maxBatch bounds one batch statement.
const maxBatch = 512

// maxBeginBatch bounds a batch of Begins: each takes an advisory lock per
// tenant, and the server's lock table is shared by everyone on it. With eight
// flushers a proxy holds at most about a thousand at once.
const maxBeginBatch = 128

// releaseChunk is how many pins one Release transaction takes: it holds an
// advisory lock for each until it commits.
const releaseChunk = 256

// WithCompleteFlushers sets how many batches of Complete calls run in the store
// at once. Complete calls that arrive while a batch is running wait for the next
// one, so the store gets one UPDATE per tenant and batch instead of one per
// transaction: with one tenant writing 800 transactions a second, 16 or more
// concurrent per-transaction updates of the one pin row queued behind each other
// and the store stopped keeping up (docs/proxy.md). Zero turns batching off:
// every Complete is its own statement. Negative values are ignored.
func WithCompleteFlushers(n int) Option {
	return func(s *Store) {
		if n >= 0 {
			s.completeFlushers = n
		}
	}
}

// WithBeginFlushers sets how many batches of Begin calls run in the store at
// once. A batch holds one connection and makes one commit for many Begins, so
// with a store that waits for a synchronous standby the pool no longer limits
// them to one Begin per connection per commit. A Begin that arrives when a
// flusher is free goes alone, as one statement. Zero turns batching off.
// Negative values are ignored.
func WithBeginFlushers(n int) Option {
	return func(s *Store) {
		if n >= 0 {
			s.beginFlushers = n
		}
	}
}

// WithPoolSize sets the most connections the store opens, unless the connection
// string sets pool_max_conns, which wins. Values of zero or less are ignored.
func WithPoolSize(n int) Option {
	return func(s *Store) {
		if n > 0 {
			s.poolSize = n
		}
	}
}

// autoDirectCalls stands for the default number of direct calls: what the pool
// has left after one connection for each flusher, half for Begin and half for
// Complete, so that direct calls and batches together never need more
// connections than there are. With the default pool of 32 that is 10 each.
const autoDirectCalls = -1

// WithDirectCalls sets how many Begin calls, and how many Complete calls, may
// run as single statements at once, one for each tenant at most. Calls beyond
// that, and further calls for a tenant that has one running, go in batches.
// Zero sends every call through a batch. Negative values are ignored. The
// default follows the pool size.
func WithDirectCalls(n int) Option {
	return func(s *Store) {
		if n >= 0 {
			s.directCalls = n
		}
	}
}

var errClosed = errors.New("pin store is closed")

// queue collects calls and hands them in batches to flush, from n goroutines. A
// call waits only if every flusher is busy, so a lone call is never delayed.
type queue[R any] struct {
	// max bounds one batch.
	max     int
	mu      sync.Mutex
	pending []*R
	wake    chan struct{}
	stop    chan struct{}
	wg      sync.WaitGroup
	once    sync.Once
	closed  bool
	fail    func(*R, error)
	// direct holds the tenants that have a call running as a statement of its
	// own, outside the queue; directMax bounds how many there may be.
	direct    map[string]struct{}
	directMax int
	// flushing counts the batches being written.
	flushing int
	// key, if set, makes batches exclusive by tenant: a batch takes only calls
	// of tenants that no other batch and no direct call is working on (busy),
	// so two statements never wait for each other on a tenant's pin row and
	// batches for different tenants run side by side. waiting counts the
	// queued calls of each tenant.
	// spare reports whether the pool has a connection that nobody is using.
	spare func() bool
	// eager lets a call go directly while batches are being written.
	eager   bool
	key     func(*R) string
	busy    map[string]struct{}
	waiting map[string]int
	// batches, calls and multi count what was flushed: batches, calls in them, and batches of more than one call.
	batches, calls, multi atomic.Int64
}

func newQueue[R any](n, direct int, flush func([]*R), fail func(*R, error)) *queue[R] {
	q := &queue[R]{wake: make(chan struct{}, 1), stop: make(chan struct{}), fail: fail, direct: map[string]struct{}{}, directMax: direct, max: maxBatch}
	for range n {
		q.wg.Add(1)
		go func() {
			defer q.wg.Done()
			for {
				select {
				case <-q.stop:
					return
				case <-q.wake:
				}
				for {
					reqs := q.take()
					if len(reqs) == 0 {
						break
					}
					// Let another flusher start on what is left.
					q.signal()
					q.batches.Add(1)
					q.calls.Add(int64(len(reqs)))
					if len(reqs) > 1 {
						q.multi.Add(1)
					}
					flush(reqs)
					q.mu.Lock()
					q.flushing--
					if q.key != nil {
						for _, r := range reqs {
							delete(q.busy, q.key(r))
						}
					}
					q.mu.Unlock()
				}
			}
		}()
	}
	return q
}

func (q *queue[R]) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *queue[R]) take() []*R {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.key != nil {
		return q.takeFree()
	}
	n := min(len(q.pending), q.max)
	reqs := q.pending[:n:n]
	q.pending = q.pending[n:]
	if n > 0 {
		q.flushing++
	}
	return reqs
}

// room reports whether one more call may go directly: always below directMax,
// and beyond it while nothing is queued or being written and the pool has a
// connection nobody uses (spare). So a small pool under light load sends
// everything directly, as without batching, and under load the connections
// are left to the batches. The caller holds mu.
func (q *queue[R]) room() bool {
	if len(q.direct) < q.directMax {
		return true
	}
	return q.directMax > 0 && q.spare != nil && len(q.pending) == 0 && q.flushing == 0 && q.spare()
}

// takeFree takes the queued calls of tenants nobody is working on, and marks
// those tenants busy. The caller holds mu.
func (q *queue[R]) takeFree() []*R {
	var reqs []*R
	rest := q.pending[:0]
	mine := map[string]struct{}{}
	for _, r := range q.pending {
		k := q.key(r)
		_, got := mine[k]
		if _, busy := q.busy[k]; len(reqs) < q.max && (got || !busy) {
			reqs = append(reqs, r)
			mine[k] = struct{}{}
			q.busy[k] = struct{}{}
			if q.waiting[k]--; q.waiting[k] <= 0 {
				delete(q.waiting, k)
			}
			continue
		}
		rest = append(rest, r)
	}
	clear(q.pending[len(rest):])
	q.pending = rest
	if len(reqs) > 0 {
		q.flushing++
	}
	return reqs
}

// alone reports whether the caller may run its call for tenant as a statement
// of its own right now; the caller then calls release. It may when no other
// call for that tenant is doing so, fewer than directMax calls are, and nothing
// is queued or being written as a batch.
//
// So a proxy whose tenants each have one transaction at a time sends every call
// directly, exactly as without batching, and nothing waits for a flusher. As
// soon as calls pile up, on one tenant or because directMax is reached, they
// queue: under load nearly everything goes in batches, which is where they pay.
//
// A queue with a key (Complete) is exclusive by tenant: a call goes directly
// whenever nobody is working on its tenant and none of its tenant's calls is
// waiting, whatever other tenants' batches are doing, and one tenant's pin row
// is never updated by two statements at once. An eager queue (Begin) lets a
// call go directly while batches run.
func (q *queue[R]) alone(tenant string) (release func(), ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.key != nil {
		// Exclusive by tenant: other tenants' batches do not matter, only that
		// nobody is working on this tenant and none of its calls is waiting
		// (they came first).
		if _, busy := q.busy[tenant]; busy || !q.room() || q.waiting[tenant] > 0 {
			return nil, false
		}
		q.direct[tenant], q.busy[tenant] = struct{}{}, struct{}{}
		return func() {
			q.mu.Lock()
			delete(q.direct, tenant)
			delete(q.busy, tenant)
			wake := q.waiting[tenant] > 0
			q.mu.Unlock()
			if wake {
				q.signal()
			}
		}, true
	}
	if _, busy := q.direct[tenant]; busy || !q.room() || (!q.eager && (q.flushing > 0 || len(q.pending) > 0)) {
		return nil, false
	}
	q.direct[tenant] = struct{}{}
	return func() {
		q.mu.Lock()
		delete(q.direct, tenant)
		q.mu.Unlock()
	}, true
}

// add queues r; it reports false if the queue is closed.
func (q *queue[R]) add(r *R) bool {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return false
	}
	q.pending = append(q.pending, r)
	if q.key != nil {
		q.waiting[q.key(r)]++
	}
	q.mu.Unlock()
	q.signal()
	return true
}

func (q *queue[R]) close() {
	q.once.Do(func() { close(q.stop) })
	q.wg.Wait()
	// Whatever is still queued is answered, so no caller waits for ever.
	q.mu.Lock()
	q.closed = true
	rest := q.pending
	q.pending = nil
	q.mu.Unlock()
	for _, r := range rest {
		q.fail(r, errClosed)
	}
}

func (s *Store) startBatchers() {
	// Flushers never take more than three quarters of the pool: a quarter at
	// most for Complete and half for Begin.
	conns := int(s.pool.Config().MaxConns)
	if s.completeFlushers > 0 {
		s.completeFlushers = min(s.completeFlushers, max(1, conns/4))
	}
	if s.beginFlushers > 0 {
		s.beginFlushers = min(s.beginFlushers, max(1, conns/2))
	}
	if s.directCalls == autoDirectCalls {
		s.directCalls = max(1, (int(s.pool.Config().MaxConns)-s.completeFlushers-s.beginFlushers)/2)
	}
	spare := func() bool { return s.pool.Stat().AcquiredConns() < s.pool.Config().MaxConns }
	if s.completeFlushers > 0 {
		s.completes = newQueue(s.completeFlushers, s.directCalls, s.flushCompletes, func(r *completeReq, err error) { r.done <- err })
		// A Complete locks its tenant's pin row, so batches are exclusive by tenant.
		s.completes.spare = spare
		s.completes.key, s.completes.busy, s.completes.waiting = func(r *completeReq) string { return r.tenant }, map[string]struct{}{}, map[string]int{}
	}
	if s.beginFlushers > 0 {
		s.begins = newQueue(s.beginFlushers, s.directCalls, s.flushBegins, func(r *beginReq, err error) { r.done <- beginRes{err: err} })
		// Begins of different tenants do not wait for each other in the store
		// (their locks are shared), so one may go directly while batches run.
		s.begins.eager, s.begins.spare = true, spare
		s.begins.max = maxBeginBatch
	}
}

func (s *Store) closeBatchers() {
	if s.completes != nil {
		s.completes.close()
	}
	if s.begins != nil {
		s.begins.close()
	}
}

// completeReq is one waiting Complete.
type completeReq struct {
	id     int64
	tenant string
	lsn    int64
	now    int64
	// read: the transaction wrote nothing, so only its record goes and the
	// pin stays as it was (CompleteRead).
	read bool
	done chan error
}

// completeBatch deletes the records and advances each tenant's pin once, to the
// highest position among its records that were there. It returns the ids it
// deleted. Each batch is one transaction, so a transaction's record is deleted
// and its pin advanced together, as with a single Complete: Release and
// FinishDrain never see one without the other. The pins are locked first, in
// tenant order, as Release does, so two batches and a Release cannot wait for
// each other.
const completeBatch = `WITH b AS (
  SELECT * FROM unnest($1::bigint[], $2::text[], $3::bigint[], $6::boolean[]) AS t(id, tenant, lsn, write)
), d AS (
  DELETE FROM walpin_store.txns x USING b
  WHERE x.id = b.id AND x.tenant = b.tenant AND x.holder = $4 RETURNING x.id, x.tenant
), m AS (
  SELECT b.tenant, max(b.lsn) AS lsn FROM b JOIN d ON d.id = b.id AND d.tenant = b.tenant WHERE b.write GROUP BY b.tenant
), u AS (
  UPDATE walpin_store.pins p SET lsn = greatest(p.lsn, m.lsn), last_write = $5 FROM m WHERE p.tenant = m.tenant
)
SELECT id FROM d`

func (s *Store) flushCompletes(reqs []*completeReq) {
	if len(reqs) == 1 {
		// One call: the single statement, one round trip.
		reqs[0].done <- s.completeOne(context.Background(), reqs[0])
		return
	}
	ids := make([]int64, len(reqs))
	tenants := make([]string, len(reqs))
	lsns := make([]int64, len(reqs))
	writes := make([]bool, len(reqs))
	// Only the pins that a write will advance are locked: a read leaves its
	// pin alone, as CompleteRead does.
	written := []string{}
	var now int64
	for i, r := range reqs {
		ids[i], tenants[i], lsns[i], writes[i] = r.id, r.tenant, r.lsn, !r.read
		if !r.read {
			written = append(written, r.tenant)
			now = max(now, r.now)
		}
	}
	deleted := map[int64]bool{}
	// Both statements go in one message and run as one transaction: one round
	// trip, as for a single Complete.
	err := s.statement(context.Background(), func(ctx context.Context, q *pgxpool.Conn) error {
		clear(deleted)
		var b pgx.Batch
		b.Queue("SELECT 1 FROM walpin_store.pins WHERE tenant = ANY($1) ORDER BY tenant FOR NO KEY UPDATE", written)
		b.Queue(completeBatch, ids, tenants, lsns, string(s.holder), now, writes)
		br := q.SendBatch(ctx, &b)
		defer br.Close()
		if _, err := br.Exec(); err != nil {
			return err
		}
		rows, err := br.Query()
		if err != nil {
			return err
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		for _, id := range got {
			deleted[id] = true
		}
		return br.Close()
	})
	for _, r := range reqs {
		switch {
		case err != nil:
			r.done <- err
		case deleted[r.id]:
			// A token given twice in one batch is deleted once; the second call
			// finds it gone, as it would one at a time.
			delete(deleted, r.id)
			r.done <- nil
		default:
			r.done <- pin.ErrUnknownToken
		}
	}
}

// complete ends one transaction, queueing it for a batch if batching is on.
func (s *Store) complete(ctx context.Context, tenant string, t pin.Token, v int64, read bool) error {
	r := &completeReq{id: int64(t), tenant: tenant, lsn: v, now: s.now().UnixNano(), read: read}
	if s.completes == nil {
		return s.completeOne(ctx, r)
	}
	if release, ok := s.completes.alone(tenant); ok {
		defer release()
		return s.completeOne(ctx, r)
	}
	r.done = make(chan error, 1)
	if !s.completes.add(r) {
		return errClosed
	}
	select {
	case err := <-r.done:
		return err
	case <-ctx.Done():
		// The batch may still record it; the caller's retry then finds the
		// token gone, which it treats as done.
		return ctx.Err()
	}
}
