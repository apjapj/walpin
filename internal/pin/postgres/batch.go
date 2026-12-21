package postgres

import (
	"context"
	"sync"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/pin"
)

// DefaultCompleteFlushers is how many batches of Completes can be in the store
// at once.
const DefaultCompleteFlushers = 2

// maxBatch bounds one batch statement.
const maxBatch = 512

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
			s.flushers = n
		}
	}
}

// completeReq is one waiting Complete.
type completeReq struct {
	id     int64
	tenant string
	lsn    int64
	now    int64
	done   chan error
}

// batcher collects Complete calls and writes them together. Each batch is one
// transaction, so a transaction's record is deleted and its pin advanced
// together, as with a single Complete: Release and FinishDrain never see one
// without the other.
type batcher struct {
	mu      sync.Mutex
	pending []*completeReq
	wake    chan struct{}
	stop    chan struct{}
	wg      sync.WaitGroup
	once    sync.Once
	closed  bool
}

func (s *Store) startBatcher() {
	if s.flushers <= 0 {
		return
	}
	b := &batcher{wake: make(chan struct{}, 1), stop: make(chan struct{})}
	s.batch = b
	for range s.flushers {
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			for {
				select {
				case <-b.stop:
					return
				case <-b.wake:
				}
				for {
					reqs := b.take()
					if len(reqs) == 0 {
						break
					}
					// Let another flusher start on what is left.
					b.signal()
					s.flush(reqs)
				}
			}
		}()
	}
}

func (b *batcher) signal() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

func (b *batcher) take() []*completeReq {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := min(len(b.pending), maxBatch)
	reqs := b.pending[:n:n]
	b.pending = b.pending[n:]
	return reqs
}

func (b *batcher) close() {
	b.once.Do(func() { close(b.stop) })
	b.wg.Wait()
	// Whatever is still queued is answered, so no caller waits for ever.
	b.mu.Lock()
	b.closed = true
	rest := b.pending
	b.pending = nil
	b.mu.Unlock()
	for _, r := range rest {
		r.done <- errClosed
	}
}

// completeBatch deletes the records and advances each tenant's pin once, to the
// highest position among its records that were there. It returns the ids it
// deleted. The pins are locked first, in tenant order, as Release does, so two
// batches and a Release cannot wait for each other.
const completeBatch = `WITH b AS (
  SELECT * FROM unnest($1::bigint[], $2::text[], $3::bigint[]) AS t(id, tenant, lsn)
), d AS (
  DELETE FROM walpin_store.txns x USING b
  WHERE x.id = b.id AND x.tenant = b.tenant AND x.holder = $4 RETURNING x.id, x.tenant
), m AS (
  SELECT b.tenant, max(b.lsn) AS lsn FROM b JOIN d ON d.id = b.id AND d.tenant = b.tenant GROUP BY b.tenant
), u AS (
  UPDATE walpin_store.pins p SET lsn = greatest(p.lsn, m.lsn), last_write = $5 FROM m WHERE p.tenant = m.tenant
)
SELECT id FROM d`

func (s *Store) flush(reqs []*completeReq) {
	var err error
	deleted := map[int64]bool{}
	if len(reqs) == 1 {
		// One call: the single statement, one round trip.
		r := reqs[0]
		err = s.completeOne(context.Background(), r)
		r.done <- err
		return
	}
	ids := make([]int64, len(reqs))
	tenants := make([]string, len(reqs))
	lsns := make([]int64, len(reqs))
	var now int64
	for i, r := range reqs {
		ids[i], tenants[i], lsns[i] = r.id, r.tenant, r.lsn
		now = max(now, r.now)
	}
	err = s.write(context.Background(), func(tx pgx.Tx) error {
		clear(deleted)
		if _, err := tx.Exec(context.Background(), "SELECT 1 FROM walpin_store.pins WHERE tenant = ANY($1) ORDER BY tenant FOR NO KEY UPDATE", tenants); err != nil {
			return err
		}
		rows, err := tx.Query(context.Background(), completeBatch, ids, tenants, lsns, string(s.holder), now)
		if err != nil {
			return err
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		for _, id := range got {
			deleted[id] = true
		}
		return err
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
func (s *Store) complete(ctx context.Context, tenant string, t pin.Token, v int64) error {
	if s.batch == nil {
		return s.completeOne(ctx, &completeReq{id: int64(t), tenant: tenant, lsn: v, now: s.now().UnixNano()})
	}
	r := &completeReq{id: int64(t), tenant: tenant, lsn: v, now: s.now().UnixNano(), done: make(chan error, 1)}
	s.batch.mu.Lock()
	if s.batch.closed {
		s.batch.mu.Unlock()
		return errClosed
	}
	s.batch.pending = append(s.batch.pending, r)
	s.batch.mu.Unlock()
	s.batch.signal()
	select {
	case err := <-r.done:
		return err
	case <-ctx.Done():
		// The batch may still record it; the caller's retry then finds the
		// token gone, which it treats as done.
		return ctx.Err()
	}
}
