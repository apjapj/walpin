// Package postgres is a pin.Store kept in a PostgreSQL database, shared by
// proxies on several hosts. Use a database server that is neither blue nor
// green.
//
// Transactions run at READ COMMITTED and rely on row locks:
//
//   - Begin takes FOR KEY SHARE on the pin, so Begins for one tenant run side by
//     side and a Complete does not block them.
//   - Whatever drops a pin or starts a drain takes FOR UPDATE first, and only
//     then looks for in-flight records, in a later statement that sees every
//     Begin it waited for.
//   - Begin takes FOR KEY SHARE on its holder and Condemn takes FOR UPDATE, so a
//     reaper sees every record of a holder it condemned.
//
// Locks are taken on holders before pins, and on pins before txns.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/apjapj/walpin/internal/pin"
)

const (
	schemaVersion = 1
	drainPoll     = 10 * time.Millisecond
	maxAttempts   = 5
)

// DefaultTimeout bounds each call to the store unless WithTimeout says
// otherwise.
const DefaultTimeout = 5 * time.Second

// Option changes how Open behaves.
type Option func(*Store)

// WithTimeout bounds each call to the store, so that a server or network that
// has stopped answering cannot hold a caller for ever. Waiting for a drain is
// bounded by the caller's context instead. Values of zero or less are ignored.
func WithTimeout(d time.Duration) Option {
	return func(s *Store) {
		if d > 0 {
			s.timeout = d
		}
	}
}

const schema = `
CREATE SCHEMA walpin_store;
CREATE TABLE walpin_store.meta (version integer NOT NULL);
CREATE TABLE walpin_store.pins (
	tenant      text PRIMARY KEY,
	owner       text NOT NULL CHECK (owner IN ('blue', 'green')),
	lsn         bigint NOT NULL DEFAULT 0,
	last_write  bigint NOT NULL DEFAULT 0,
	drain_id    bigint NOT NULL DEFAULT 0,
	drain_until bigint NOT NULL DEFAULT 0
);
CREATE TABLE walpin_store.txns (
	id      bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	tenant  text NOT NULL REFERENCES walpin_store.pins (tenant),
	holder  text NOT NULL,
	started bigint NOT NULL
);
CREATE INDEX txns_tenant ON walpin_store.txns (tenant);
CREATE INDEX txns_holder ON walpin_store.txns (holder);
CREATE TABLE walpin_store.holders (
	id        text PRIMARY KEY,
	until     bigint NOT NULL,
	condemned boolean NOT NULL DEFAULT false,
	reaped    boolean NOT NULL DEFAULT false
);
`

// Store is a PostgreSQL-backed pin.Store. Times come from the caller's clock,
// so hosts sharing a store need synchronised clocks.
type Store struct {
	pool    *pgxpool.Pool
	holder  pin.HolderID
	minHold time.Duration
	now     func() time.Time
	timeout time.Duration
}

var (
	_ pin.Store     = (*Store)(nil)
	_ pin.Inspector = (*Store)(nil)
	_ pin.Epochal   = (*Store)(nil)
)

func connect(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		// The parser's error can repeat the string, password included.
		return nil, errors.New("pin store: invalid connection string")
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("pin store: %w", err)
	}
	return pool, nil
}

// Init creates an empty store in the database. It fails if one is there.
//
// An empty store says that no tenant is pinned. Only initialise one when
// replication has caught up in both directions and no earlier writer is still
// running.
func Init(ctx context.Context, dsn string) error {
	pool, err := connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, schema); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "INSERT INTO walpin_store.meta VALUES ($1)", schemaVersion)
		return err
	})
	if err != nil {
		return fmt.Errorf("pin store: %w", err)
	}
	return nil
}

// Open opens an initialised store. It never creates one. A pin is held for at
// least minHold after its last completed write. now may be nil.
//
// It refuses a server with synchronous_commit or fsync off: a pin that a crash
// can forget is not a pin.
func Open(ctx context.Context, dsn string, minHold time.Duration, now func() time.Time, opts ...Option) (*Store, error) {
	s := &Store{holder: pin.NewHolderID(), minHold: minHold, now: now, timeout: DefaultTimeout}
	for _, o := range opts {
		o(s)
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	pool, err := connect(ctx, dsn)
	if err != nil {
		return nil, err
	}
	var v int
	var syncCommit, fsync string
	err = pool.QueryRow(ctx, "SELECT version, current_setting('synchronous_commit'), current_setting('fsync')"+
		" FROM walpin_store.meta").Scan(&v, &syncCommit, &fsync)
	switch {
	case err != nil:
		err = fmt.Errorf("pin store is not initialised or not reachable: %w", err)
	case v != schemaVersion:
		err = fmt.Errorf("pin store has schema version %d, want %d", v, schemaVersion)
	case syncCommit == "off" || fsync == "off":
		err = fmt.Errorf("pin store: synchronous_commit is %s and fsync is %s; neither may be off", syncCommit, fsync)
	}
	if err != nil {
		pool.Close()
		return nil, err
	}
	if s.now == nil {
		s.now = time.Now
	}
	s.pool = pool
	return s, nil
}

// Close closes the connections. It waits no longer than the call timeout:
// tidying up a connection to a silent server can take much longer.
func (s *Store) Close() error {
	closed := make(chan struct{})
	go func() {
		s.pool.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(s.timeout):
	}
	return nil
}

// write runs f in a transaction, again if the server chose it as a deadlock
// victim. Any other error is returned: after a failed commit the outcome may be
// unknown, and repeating it could record a transaction twice.
func (s *Store) write(ctx context.Context, f func(pgx.Tx) error) (err error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	for range maxAttempts {
		err = pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, f)
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != "40P01" && pe.Code != "40001" {
			break
		}
	}
	switch {
	case err == nil, errors.Is(err, errHeld), errors.Is(err, errRetry), errors.Is(err, pin.ErrFenced),
		errors.Is(err, pin.ErrUnknownToken), errors.Is(err, pin.ErrDraining), errors.Is(err, pin.ErrNotCondemned):
		return err
	}
	return fmt.Errorf("pin store: %w", err)
}

var (
	errHeld  = errors.New("held by drain")
	errRetry = errors.New("pin changed; try again")
)

// epochColumns name the server and its timeline. Both are readable by any role.
// The timeline is the first part of the name of the current WAL file.
const epochColumns = "(SELECT system_identifier::text FROM pg_control_system())," +
	" ('x' || left(pg_walfile_name(pg_current_wal_lsn()), 8))::bit(32)::int"

// Epoch implements pin.Epochal.
func (s *Store) Epoch(ctx context.Context) (e pin.Epoch, err error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	if err := s.pool.QueryRow(ctx, "SELECT "+epochColumns).Scan(&e.System, &e.Timeline); err != nil {
		return pin.Epoch{}, fmt.Errorf("pin store: %w", err)
	}
	return e, nil
}

// Begin implements pin.Store.
func (s *Store) Begin(ctx context.Context, tenant string, preferred pin.Cluster) (pin.Cluster, pin.Token, error) {
	owner, tok, _, err := s.BeginEpoch(ctx, tenant, preferred)
	return owner, tok, err
}

// BeginEpoch implements pin.Epochal.
func (s *Store) BeginEpoch(ctx context.Context, tenant string, preferred pin.Cluster) (pin.Cluster, pin.Token, pin.Epoch, error) {
	for {
		var owner pin.Cluster
		var epoch pin.Epoch
		var id, expired int64
		err := s.write(ctx, func(tx pgx.Tx) error {
			expired = 0
			if err := s.refuseCondemned(ctx, tx); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO walpin_store.pins (tenant, owner) VALUES ($1, $2)"+
				" ON CONFLICT (tenant) DO NOTHING", tenant, string(preferred)); err != nil {
				return err
			}
			now := s.now().UnixNano()
			var drain, until int64
			err := tx.QueryRow(ctx, "SELECT owner, drain_id, drain_until, "+epochColumns+" FROM walpin_store.pins"+
				" WHERE tenant = $1 FOR KEY SHARE", tenant).Scan(&owner, &drain, &until, &epoch.System, &epoch.Timeline)
			if errors.Is(err, pgx.ErrNoRows) {
				return errRetry // released between the two statements
			}
			if err != nil {
				return err
			}
			// A locking read returns the newest committed row, and StartDrain
			// cannot take FOR UPDATE while this lock is held.
			if drain != 0 && now < until {
				return errHeld
			}
			if drain != 0 {
				// Clearing it here would upgrade a shared lock and invite
				// deadlocks, so do it in its own transaction.
				expired = drain
				return errRetry
			}
			return tx.QueryRow(ctx, "INSERT INTO walpin_store.txns (tenant, holder, started) VALUES ($1, $2, $3) RETURNING id",
				tenant, string(s.holder), now).Scan(&id)
		})
		switch {
		case err == nil:
			return owner, pin.Token(id), epoch, nil
		case errors.Is(err, errRetry):
			if expired != 0 {
				if _, err := s.exec(ctx, "UPDATE walpin_store.pins SET drain_id = 0 WHERE tenant = $1 AND drain_id = $2", tenant, expired); err != nil {
					return "", 0, pin.Epoch{}, err
				}
			}
			if err := ctx.Err(); err != nil {
				return "", 0, pin.Epoch{}, fmt.Errorf("pin store: %w", err)
			}
			continue
		case !errors.Is(err, errHeld):
			return "", 0, pin.Epoch{}, err
		}
		select {
		case <-time.After(drainPoll):
		case <-ctx.Done():
			return "", 0, pin.Epoch{}, fmt.Errorf("waiting for drain of %q: %w", tenant, ctx.Err())
		}
	}
}

func (s *Store) refuseCondemned(ctx context.Context, tx pgx.Tx) error {
	var condemned bool
	err := tx.QueryRow(ctx, "SELECT condemned FROM walpin_store.holders WHERE id = $1 FOR KEY SHARE", string(s.holder)).Scan(&condemned)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return err
	case condemned:
		return pin.ErrFenced
	}
	return nil
}

// deleteTxn matches the holder too: after a failover another proxy's record on
// the new server can have the same number.
func deleteTxn(ctx context.Context, tx pgx.Tx, holder pin.HolderID, tenant string, t pin.Token) error {
	tag, err := tx.Exec(ctx, "DELETE FROM walpin_store.txns WHERE id = $1 AND tenant = $2 AND holder = $3", int64(t), tenant, string(holder))
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return pin.ErrUnknownToken
	}
	return nil
}

func toInt(lsn pin.LSN) (int64, error) {
	if uint64(lsn) > math.MaxInt64 {
		return 0, fmt.Errorf("LSN %d is too large to store", lsn)
	}
	return int64(lsn), nil
}

const advance = "UPDATE walpin_store.pins SET lsn = greatest(lsn, $1), last_write = $2 WHERE tenant = $3"

// Complete implements pin.Store.
func (s *Store) Complete(ctx context.Context, tenant string, t pin.Token, lsn pin.LSN) error {
	v, err := toInt(lsn)
	if err != nil {
		return err
	}
	return s.write(ctx, func(tx pgx.Tx) error {
		// Pin first, then record; an unknown token rolls both back.
		if _, err := tx.Exec(ctx, advance, v, s.now().UnixNano(), tenant); err != nil {
			return err
		}
		return deleteTxn(ctx, tx, s.holder, tenant, t)
	})
}

// CompleteRead implements pin.Store.
func (s *Store) CompleteRead(ctx context.Context, tenant string, t pin.Token) error {
	return s.write(ctx, func(tx pgx.Tx) error { return deleteTxn(ctx, tx, s.holder, tenant, t) })
}

func (s *Store) exec(ctx context.Context, query string, args ...any) (n int64, err error) {
	err = s.write(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, query, args...)
		n = tag.RowsAffected()
		return err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

const idle = "NOT EXISTS (SELECT 1 FROM walpin_store.txns t WHERE t.tenant = pins.tenant)"

// Release implements pin.Store.
func (s *Store) Release(ctx context.Context, owner pin.Cluster, confirmed pin.LSN) (n int, err error) {
	v, err := toInt(confirmed)
	if err != nil {
		return 0, err
	}
	err = s.write(ctx, func(tx pgx.Tx) error {
		now := s.now()
		where := "owner = $1 AND lsn <= $2 AND last_write <= $3 AND (drain_id = 0 OR drain_until <= $4) AND " + idle
		args := []any{string(owner), v, now.Add(-s.minHold).UnixNano(), now.UnixNano()}
		// A pin someone is using is skipped: it is not releasable anyway.
		rows, err := tx.Query(ctx, "SELECT tenant FROM walpin_store.pins WHERE "+where+
			" ORDER BY tenant FOR UPDATE SKIP LOCKED", args...)
		if err != nil {
			return err
		}
		locked, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(locked) == 0 {
			n = 0
			return err
		}
		// Checked again: this statement sees transactions that began while the
		// first one was running.
		tag, err := tx.Exec(ctx, "DELETE FROM walpin_store.pins WHERE "+where+" AND tenant = ANY($5)", append(args, locked)...)
		n = int(tag.RowsAffected())
		return err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// lockPin takes FOR UPDATE on a tenant's pin, if it has one.
func lockPin(ctx context.Context, tx pgx.Tx, tenant string) (owner pin.Cluster, drain, until int64, ok bool, err error) {
	err = tx.QueryRow(ctx, "SELECT owner, drain_id, drain_until FROM walpin_store.pins WHERE tenant = $1 FOR UPDATE",
		tenant).Scan(&owner, &drain, &until)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, 0, false, nil
	}
	return owner, drain, until, err == nil, err
}

// StartDrain implements pin.Store.
func (s *Store) StartDrain(ctx context.Context, tenant string, lease time.Duration) (id pin.DrainID, owner pin.Cluster, pinned bool, err error) {
	next := rand.Int64N(math.MaxInt64-1) + 1
	err = s.write(ctx, func(tx pgx.Tx) error {
		o, drain, until, ok, err := lockPin(ctx, tx, tenant)
		owner, pinned = o, ok
		if err != nil || !ok {
			return err
		}
		now := s.now()
		if drain != 0 && now.UnixNano() < until {
			return pin.ErrDraining
		}
		_, err = tx.Exec(ctx, "UPDATE walpin_store.pins SET drain_id = $1, drain_until = $2 WHERE tenant = $3",
			next, now.Add(lease).UnixNano(), tenant)
		return err
	})
	if err != nil {
		return 0, "", pinned, err
	}
	if !pinned {
		return 0, "", false, nil
	}
	return pin.DrainID(next), owner, true, nil
}

// FinishDrain implements pin.Store.
func (s *Store) FinishDrain(ctx context.Context, tenant string, id pin.DrainID, confirmed pin.LSN) (done bool, err error) {
	v, err := toInt(confirmed)
	if err != nil {
		return false, err
	}
	err = s.write(ctx, func(tx pgx.Tx) error {
		done = false
		if _, _, _, ok, err := lockPin(ctx, tx, tenant); err != nil || !ok {
			return err
		}
		tag, err := tx.Exec(ctx, "DELETE FROM walpin_store.pins WHERE tenant = $1 AND drain_id = $2 AND drain_until > $3 AND lsn <= $4 AND "+idle,
			tenant, int64(id), s.now().UnixNano(), v)
		done = tag.RowsAffected() == 1
		return err
	})
	return done && err == nil, err
}

// CancelDrain implements pin.Store.
func (s *Store) CancelDrain(ctx context.Context, tenant string, id pin.DrainID) error {
	_, err := s.exec(ctx, "UPDATE walpin_store.pins SET drain_id = 0 WHERE tenant = $1 AND drain_id = $2", tenant, int64(id))
	return err
}

// Holder implements pin.Store.
func (s *Store) Holder() pin.HolderID { return s.holder }

// Heartbeat implements pin.Store.
func (s *Store) Heartbeat(ctx context.Context, ttl time.Duration) error {
	n, err := s.exec(ctx, "INSERT INTO walpin_store.holders AS h (id, until) VALUES ($1, $2)"+
		" ON CONFLICT (id) DO UPDATE SET until = excluded.until WHERE NOT h.condemned",
		string(s.holder), s.now().Add(ttl).UnixNano())
	if err == nil && n == 0 {
		return pin.ErrFenced
	}
	return err
}

// Condemn implements pin.Store.
func (s *Store) Condemn(ctx context.Context) (out []pin.HolderID, err error) {
	err = s.write(ctx, func(tx pgx.Tx) error {
		// FOR UPDATE waits for the holder's Begins and rechecks the lease.
		rows, err := tx.Query(ctx, "SELECT id FROM walpin_store.holders WHERE until <= $1 AND NOT condemned ORDER BY id FOR UPDATE", s.now().UnixNano())
		if err != nil {
			return err
		}
		expired, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE walpin_store.holders SET condemned = true WHERE id = ANY($1)", expired); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, "SELECT id FROM walpin_store.holders WHERE condemned AND NOT reaped ORDER BY id")
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowTo[pin.HolderID])
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Reap implements pin.Store.
func (s *Store) Reap(ctx context.Context, holder pin.HolderID, at map[pin.Cluster]pin.LSN) (n int, err error) {
	err = s.write(ctx, func(tx pgx.Tx) error {
		n = 0
		var condemned bool
		err := tx.QueryRow(ctx, "SELECT condemned FROM walpin_store.holders WHERE id = $1 FOR UPDATE", string(holder)).Scan(&condemned)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !condemned {
			return pin.ErrNotCondemned
		}
		if err != nil {
			return err
		}
		type record struct {
			Tenant string
			Owner  pin.Cluster
		}
		rows, err := tx.Query(ctx, "SELECT p.tenant, p.owner FROM walpin_store.pins p WHERE p.tenant IN"+
			" (SELECT tenant FROM walpin_store.txns WHERE holder = $1) ORDER BY p.tenant FOR UPDATE", string(holder))
		if err != nil {
			return err
		}
		records, err := pgx.CollectRows(rows, pgx.RowToStructByPos[record])
		if err != nil {
			return err
		}
		for _, r := range records {
			lsn, ok := at[r.Owner]
			if !ok {
				return fmt.Errorf("no position for %s", r.Owner)
			}
			v, err := toInt(lsn)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, advance, v, s.now().UnixNano(), r.Tenant); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, "DELETE FROM walpin_store.txns WHERE holder = $1", string(holder))
		if err != nil {
			return err
		}
		n = int(tag.RowsAffected())
		_, err = tx.Exec(ctx, "UPDATE walpin_store.holders SET reaped = true WHERE id = $1", string(holder))
		return err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// Snapshot implements pin.Inspector. It reads one consistent view.
func (s *Store) Snapshot(ctx context.Context) (snap pin.Snapshot, err error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err = pgx.BeginTxFunc(ctx, s.pool, opts, func(tx pgx.Tx) error {
		now := s.now().UnixNano()
		rows, err := tx.Query(ctx, `SELECT p.tenant, p.owner, p.lsn, p.last_write, p.drain_id, p.drain_until,
			(SELECT count(*) FROM walpin_store.txns t WHERE t.tenant = p.tenant) FROM walpin_store.pins p ORDER BY p.tenant`)
		if err != nil {
			return err
		}
		var p pin.PinInfo
		var lsn, last, drain, until int64
		if _, err := pgx.ForEachRow(rows, []any{&p.Tenant, &p.Owner, &lsn, &last, &drain, &until, &p.InFlight}, func() error {
			q := p
			q.LSN = pin.LSN(lsn)
			if last != 0 {
				q.LastWrite = time.Unix(0, last)
			}
			if drain != 0 && until > now {
				q.DrainUntil = time.Unix(0, until)
			}
			snap.Pins = append(snap.Pins, q)
			return nil
		}); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT h.id, h.until, h.condemned, h.reaped,
			(SELECT count(*) FROM walpin_store.txns t WHERE t.holder = h.id),
			(SELECT coalesce(min(started), 0) FROM walpin_store.txns t WHERE t.holder = h.id) FROM walpin_store.holders h ORDER BY h.until DESC`)
		if err != nil {
			return err
		}
		var h pin.HolderInfo
		var id string
		var began int64
		_, err = pgx.ForEachRow(rows, []any{&id, &until, &h.Condemned, &h.Reaped, &h.InFlight, &began}, func() error {
			q := h
			if began != 0 {
				q.OldestBegan = time.Unix(0, began)
			}
			q.ID, q.Until = pin.HolderID(id), time.Unix(0, until)
			snap.Holders = append(snap.Holders, q)
			return nil
		})
		return err
	})
	if err != nil {
		return pin.Snapshot{}, fmt.Errorf("pin store: %w", err)
	}
	return snap, nil
}
