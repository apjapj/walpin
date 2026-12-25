package postgres

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/apjapj/walpin/internal/pin"
)

// beginRes is what one statement says about one Begin; BeginEpoch decides from
// it, as it does for a single statement.
type beginRes struct {
	owner     pin.Cluster
	epoch     pin.Epoch
	condemned bool
	found     bool
	drain     int64
	until     int64
	tok       *int64
	err       error
}

type beginReq struct {
	tenant    string
	preferred pin.Cluster
	now       int64
	done      chan beginRes
	// gone is set when the caller stopped waiting.
	gone atomic.Bool
}

// beginOnce makes one attempt, in a batch if batching is on.
func (s *Store) beginOnce(ctx context.Context, tenant string, preferred pin.Cluster, now int64) (beginRes, error) {
	if s.begins == nil {
		return s.beginAlone(ctx, tenant, preferred, now)
	}
	if release, ok := s.begins.alone(tenant); ok {
		defer release()
		return s.beginAlone(ctx, tenant, preferred, now)
	}
	r := &beginReq{tenant: tenant, preferred: preferred, now: now, done: make(chan beginRes, 1)}
	if !s.begins.add(r) {
		return beginRes{}, errClosed
	}
	select {
	case res := <-r.done:
		return res, res.err
	case <-ctx.Done():
		// Nobody will complete a record made for this call. It is taken back
		// if it is still queued, and a flusher that has it skips it; if the record is made anyway, whoever
		// gets the reply, this call or the flusher, deletes it.
		r.gone.Store(true)
		s.begins.withdraw(r)
		select {
		case res := <-r.done:
			s.dropUnclaimed(r.tenant, res)
		default:
		}
		return beginRes{}, ctx.Err()
	}
}

// dropUnclaimed deletes the record of a Begin whose caller has gone. If that
// fails the record stays in flight until the reaper clears it, as after a lost
// reply.
func (s *Store) dropUnclaimed(tenant string, res beginRes) {
	if res.tok == nil {
		return
	}
	tok := pin.Token(*res.tok)
	go func() {
		_ = s.statement(context.Background(), func(ctx context.Context, q *pgxpool.Conn) error {
			err := deleteTxn(ctx, q, s.holder, tenant, tok)
			if errors.Is(err, pin.ErrUnknownToken) {
				return nil
			}
			return err
		})
	}()
}

// reply answers one Begin. A caller that left meanwhile either takes the reply
// itself or leaves it here to be taken back.
func (s *Store) reply(r *beginReq, res beginRes) {
	r.done <- res
	if r.gone.Load() {
		select {
		case res := <-r.done:
			s.dropUnclaimed(r.tenant, res)
		default:
		}
	}
}

var (
	beginEpoch = perPart(beginEpochSQL)
	beginBatch = perPart(beginBatchSQL)
	// beginBatchGot is beginBatch for the tenants whose lock tryBegin got.
	beginBatchGot = perPart(strings.Replace(beginBatchSQL, "AS t(tenant, preferred)",
		"AS t(tenant, preferred) WHERE tenant = ANY (current_setting('walpin.begin')::text[])", 1))
)

// beginAlone is one Begin as one statement.
func (s *Store) beginAlone(ctx context.Context, tenant string, preferred pin.Cluster, now int64) (res beginRes, err error) {
	err = s.statement(ctx, func(ctx context.Context, q *pgxpool.Conn) error {
		// Both statements go in one message and run as one transaction: the
		// locks first, then the Begin with a snapshot taken after them.
		var b pgx.Batch
		b.Queue(lockBegin, []string{tenant}, string(s.holder))
		part := partAt(now)
		b.Queue(beginEpoch[part], tenant, string(preferred), string(s.holder), now)
		br := q.SendBatch(ctx, &b)
		defer br.Close()
		if _, err := br.Exec(); err != nil {
			return err
		}
		err := br.QueryRow().
			Scan(&res.condemned, &res.found, &res.owner, &res.drain, &res.until, &res.tok, &res.epoch.System, &res.epoch.Timeline)
		if errors.Is(err, pgx.ErrNoRows) {
			return errRetry // the pin was released or inserted elsewhere meanwhile
		}
		if err == nil && res.tok != nil {
			t := token(*res.tok, part)
			res.tok = &t
		}
		return err
	})
	return res, err
}

// beginBatch is beginEpoch for many Begins at once. r has one row per call.
// Each tenant's pin is created if missing, read (lockBegin ran before), and every
// call for a tenant that is not draining gets its own record; which record goes
// to which call of the same tenant does not matter. The result has one row per
// tenant, with the numbers of the records made.
const beginBatchSQL = `WITH r AS (
  SELECT * FROM unnest($1::text[], $2::text[]) AS t(tenant, preferred)
), c AS (
  SELECT condemned FROM walpin_store.holders WHERE id = $3
), i AS (
  INSERT INTO walpin_store.pins (tenant, owner)
  SELECT DISTINCT ON (tenant) tenant, preferred FROM r
  WHERE NOT coalesce((SELECT condemned FROM c), false) ORDER BY tenant
  ON CONFLICT (tenant) DO NOTHING
  RETURNING tenant, owner, drain_id, drain_until
), e AS (
  SELECT tenant, owner, drain_id, drain_until FROM walpin_store.pins
  WHERE tenant IN (SELECT tenant FROM r)
), p AS (
  SELECT * FROM i UNION ALL SELECT * FROM e
), n AS (
  INSERT INTO walpin_store.txns (tenant, holder, started)
  SELECT r.tenant, $3, $4 FROM r JOIN p ON p.tenant = r.tenant
  WHERE p.drain_id = 0 AND NOT coalesce((SELECT condemned FROM c), false)
  RETURNING id, tenant
)
SELECT t.tenant, coalesce((SELECT condemned FROM c), false), p.tenant IS NOT NULL, coalesce(p.owner, ''),
  coalesce(p.drain_id, 0), coalesce(p.drain_until, 0),
  coalesce((SELECT array_agg(n.id) FROM n WHERE n.tenant = t.tenant), '{}'::bigint[]), ` + epochColumns + `
FROM (SELECT DISTINCT tenant FROM r) t LEFT JOIN p ON p.tenant = t.tenant`

// flushBegins writes a batch of Begins of several tenants without ever waiting
// for one tenant's lock while it holds another's. It takes the locks that are
// free (tryBegin) and begins those tenants' calls; the calls of a tenant whose
// lock was not free, because a drain or a release has it or is waiting for it,
// are then written tenant by tenant, each waiting with no other tenant's lock
// held.
//
// Before, one statement asked for all the locks and waited for each in turn. A
// batch that queued behind one tenant's drain kept the shared locks it already
// had, the drains of those tenants waited for the batch, and every later Begin
// of theirs queued behind those drains: chains of waits that the server broke
// only after its deadlock timeout, if at all (loadlab, walpin-finish, 24
// December 2026).
func (s *Store) flushBegins(all []*beginReq) {
	reqs := all[:0]
	for _, r := range all {
		if !r.gone.Load() {
			reqs = append(reqs, r)
		}
	}
	if len(reqs) == 0 {
		return
	}
	rest := s.beginMany(reqs, false)
	if len(rest) == 0 {
		return
	}
	s.beginWaits.Add(int64(len(rest)))
	// The calls left over, tenant by tenant, in the order they came.
	by := map[string][]*beginReq{}
	var order []string
	for _, r := range rest {
		if _, ok := by[r.tenant]; !ok {
			order = append(order, r.tenant)
		}
		by[r.tenant] = append(by[r.tenant], r)
	}
	for _, t := range order {
		live := by[t][:0]
		for _, r := range by[t] {
			if !r.gone.Load() {
				live = append(live, r)
			}
		}
		if len(live) > 0 {
			start := time.Now()
			s.beginMany(live, true)
			waited := time.Since(start)
			for range live {
				s.beginWaited.Add(waited)
			}
		}
	}
}

// beginMany writes reqs as one statement and answers them. With wait it waits
// for the tenants' locks, and reqs should be of one tenant; without, it
// returns the calls of the tenants whose lock was not free, unanswered.
func (s *Store) beginMany(reqs []*beginReq, wait bool) (rest []*beginReq) {
	if len(reqs) == 1 && wait {
		// One call: the single statement, one round trip.
		r := reqs[0]
		res, err := s.beginAlone(context.Background(), r.tenant, r.preferred, r.now)
		res.err = err
		s.reply(r, res)
		return nil
	}
	tenants := make([]string, len(reqs))
	pref := make([]string, len(reqs))
	var now int64
	for i, r := range reqs {
		tenants[i], pref[i] = r.tenant, string(r.preferred)
		now = max(now, r.now)
	}
	type row struct {
		res beginRes
		ids []int64
	}
	var rows map[string]*row
	var part int
	err := s.statement(context.Background(), func(ctx context.Context, q *pgxpool.Conn) error {
		rows = map[string]*row{}
		var b pgx.Batch
		part = partAt(now)
		if wait {
			b.Queue(lockBegin, tenants, string(s.holder))
			b.Queue(beginBatch[part], tenants, pref, string(s.holder), now)
		} else {
			b.Queue(tryBegin, tenants, string(s.holder))
			b.Queue(beginBatchGot[part], tenants, pref, string(s.holder), now)
		}
		br := q.SendBatch(ctx, &b)
		defer br.Close()
		if _, err := br.Exec(); err != nil {
			return err
		}
		rs, err := br.Query()
		if err != nil {
			return err
		}
		defer rs.Close()
		for rs.Next() {
			var tn string
			x := &row{}
			if err := rs.Scan(&tn, &x.res.condemned, &x.res.found, &x.res.owner, &x.res.drain, &x.res.until, &x.ids,
				&x.res.epoch.System, &x.res.epoch.Timeline); err != nil {
				return err
			}
			rows[tn] = x
		}
		return rs.Err()
	})
	for _, r := range reqs {
		if err != nil {
			s.reply(r, beginRes{err: err})
			continue
		}
		x := rows[r.tenant]
		if x == nil {
			if wait {
				s.reply(r, beginRes{err: errRetry})
			} else {
				rest = append(rest, r) // its tenant's lock was not free
			}
			continue
		}
		res := x.res
		if len(x.ids) > 0 {
			id := token(x.ids[0], part)
			x.ids = x.ids[1:]
			res.tok = &id
		}
		s.reply(r, res)
	}
	return rest
}
