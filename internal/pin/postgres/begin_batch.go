package postgres

import (
	"context"
	"errors"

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
}

// beginOnce makes one attempt, in a batch if batching is on.
func (s *Store) beginOnce(ctx context.Context, tenant string, preferred pin.Cluster, now int64) (beginRes, error) {
	if s.begins == nil {
		return s.beginAlone(ctx, tenant, preferred, now)
	}
	if release, ok := s.begins.alone(); ok {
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
		// The batch may still record a transaction nobody will complete; it
		// stays in flight until the reaper clears it, as after a lost reply.
		return beginRes{}, ctx.Err()
	}
}

// beginAlone is one Begin as one statement.
func (s *Store) beginAlone(ctx context.Context, tenant string, preferred pin.Cluster, now int64) (res beginRes, err error) {
	err = s.statement(ctx, func(ctx context.Context, q *pgxpool.Conn) error {
		err := q.QueryRow(ctx, beginEpoch, tenant, string(preferred), string(s.holder), now).
			Scan(&res.condemned, &res.found, &res.owner, &res.drain, &res.until, &res.tok, &res.epoch.System, &res.epoch.Timeline)
		if errors.Is(err, pgx.ErrNoRows) {
			return errRetry // the pin was released or inserted elsewhere meanwhile
		}
		return err
	})
	return res, err
}

// beginBatch is beginEpoch for many Begins at once. r has one row per call.
// Each tenant's pin is created if missing, read with a key-share lock, and every
// call for a tenant that is not draining gets its own record; which record goes
// to which call of the same tenant does not matter. The result has one row per
// tenant, with the numbers of the records made.
const beginBatch = `WITH r AS (
  SELECT * FROM unnest($1::text[], $2::text[]) AS t(tenant, preferred)
), c AS (
  SELECT condemned FROM walpin_store.holders WHERE id = $3 FOR KEY SHARE
), i AS (
  INSERT INTO walpin_store.pins (tenant, owner)
  SELECT DISTINCT ON (tenant) tenant, preferred FROM r
  WHERE NOT coalesce((SELECT condemned FROM c), false) ORDER BY tenant
  ON CONFLICT (tenant) DO NOTHING
  RETURNING tenant, owner, drain_id, drain_until
), e AS (
  SELECT tenant, owner, drain_id, drain_until FROM walpin_store.pins
  WHERE tenant IN (SELECT tenant FROM r) ORDER BY tenant FOR KEY SHARE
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

func (s *Store) flushBegins(reqs []*beginReq) {
	if len(reqs) == 1 {
		// One call: the single statement, one round trip.
		r := reqs[0]
		res, err := s.beginAlone(context.Background(), r.tenant, r.preferred, r.now)
		res.err = err
		r.done <- res
		return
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
	err := s.statement(context.Background(), func(ctx context.Context, q *pgxpool.Conn) error {
		rows = map[string]*row{}
		rs, err := q.Query(ctx, beginBatch, tenants, pref, string(s.holder), now)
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
			r.done <- beginRes{err: err}
			continue
		}
		x := rows[r.tenant]
		if x == nil {
			r.done <- beginRes{err: errRetry}
			continue
		}
		res := x.res
		if len(x.ids) > 0 {
			id := x.ids[0]
			x.ids = x.ids[1:]
			res.tok = &id
		}
		r.done <- res
	}
}
