// Package postgres is a pin.Store kept in a PostgreSQL database, shared by
// proxies on several hosts. Use a database server that is neither blue nor
// green.
//
// Transactions run at READ COMMITTED and rely on row locks:
//
//   - Begin takes two shared advisory locks for its transaction, one on its
//     holder and one on the tenant, in a statement of its own before it reads
//     the pin. Begins run side by side and write nothing to the rows they
//     depend on (see interlock.go).
//   - Whatever drops a pin or starts a drain takes the tenant's exclusive
//     advisory lock and FOR UPDATE on the pin first, and only then looks for
//     in-flight records, in a later statement that sees every Begin it waited
//     for. The row lock is for proxies of walpin 0.43, whose Begin takes FOR
//     KEY SHARE on the pin instead.
//   - Condemn takes the holder's exclusive advisory lock and FOR UPDATE, so a
//     reaper sees every record of a holder it condemned.
//
// Locks are taken on holders before pins, and on pins before txns.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"math/rand/v2"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/apjapj/walpin"
	"github.com/apjapj/walpin/internal/hist"
	"github.com/apjapj/walpin/internal/pin"
)

const (
	schemaVersion = 3
	drainPoll     = 10 * time.Millisecond
	maxAttempts   = 5
	// defaultPoolSize is the least number of store connections, unless the
	// connection string sets pool_max_conns. A proxy transaction holds one for
	// two commits, so with a store that waits for a synchronous standby the
	// pool bounds the throughput of many tenants: 8 gave 989 tps, 32 gave 2,709
	// (16 tenants, 64 clients, docs/proxy.md). More than about 32 did not help.
	defaultPoolSize = 32
)

// DefaultTimeout bounds each call to the store unless WithTimeout says
// otherwise.
const DefaultTimeout = 5 * time.Second

// DefaultConnectTimeout bounds opening one connection to the store, name
// look-up included, unless the connection string sets connect_timeout.
const DefaultConnectTimeout = 2 * time.Second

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

var schema = `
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
	tenant  text NOT NULL,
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
` + interlockGuard + partsSchema

// Store is a PostgreSQL-backed pin.Store. Times come from the caller's clock,
// so hosts sharing a store need synchronised clocks.
type Store struct {
	pool *pgxpool.Pool
	// beat is Heartbeat's own connection. Waiting behind a busy pool, a healthy
	// proxy let its lease lapse and was fenced.
	beat    *pgxpool.Pool
	health  health
	holder  pin.HolderID
	minHold time.Duration
	now     func() time.Time
	timeout time.Duration
	slow    slowCalls
	// flushers and batch group Complete calls; see batch.go.
	completeFlushers, beginFlushers, poolSize, directCalls int
	// minConns connections are opened by Open and kept; below zero, all of them.
	minConns int
	// maxSkew, wallClock and clock compare this host's clock with the server's; see clock.go.
	maxSkew   time.Duration
	wallClock bool
	wall      func() time.Time // this host's clock; tests move it
	clock     clock
	// victims counts the times the server rolled a call back to break a deadlock and it was run again.
	victims atomic.Int64
	// beginWaits counts the Begins of a batch that had to wait for their tenant's lock on their own,
	// and beginWaited how long each then took.
	beginWaits  atomic.Int64
	beginWaited hist.Histogram
	// rotated is when this store last looked for a table to empty, rotateOK when one
	// last went well (both this host's clock, nanoseconds), rotateFails how often not.
	rotated, rotateOK, rotateFails atomic.Int64
	opened                         int64 // when this store was opened, this host's clock
	completes                      *queue[completeReq]
	begins                         *queue[beginReq]
	calls                          callStats
}

var (
	_ pin.Store     = (*Store)(nil)
	_ pin.Inspector = (*Store)(nil)
	_ pin.Epochal   = (*Store)(nil)
)

// connect makes a pool. Connections are made when first used. opts change the
// configuration last.
func connect(ctx context.Context, dsn string, size int, opts ...func(*pgxpool.Config)) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		// The parser's error can repeat the string, password included.
		return nil, errors.New("pin store: invalid connection string")
	}
	// Every proxy transaction waits for two store writes; pgx's default pool
	// (the larger of 4 and the CPU count) was the first limit under load.
	if !strings.Contains(dsn, "pool_max_conns") && int(cfg.MaxConns) < size {
		cfg.MaxConns = int32(size)
	}
	// Single-statement writes run in their own transaction; make it the same
	// isolation level as the others whatever the server's default.
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "read committed"
	// A new connection is opened inside the call that needs it, and that call
	// waits for it alone. Without a limit, one that hangs (a lost packet, a name
	// look-up that gets no answer) used up the whole call and with it the
	// transaction's -begin-wait (loadlab, walpin-finish, 27 December 2026).
	// connect_timeout in the connection string wins. The driver's own limit
	// does not cover the name look-up, so that is bounded here.
	if cfg.ConnConfig.ConnectTimeout == 0 {
		cfg.ConnConfig.ConnectTimeout = DefaultConnectTimeout
	}
	limit, lookup := cfg.ConnConfig.ConnectTimeout, cfg.ConnConfig.LookupFunc
	cfg.ConnConfig.LookupFunc = func(ctx context.Context, host string) ([]string, error) {
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		return lookup(ctx, host)
	}
	for _, o := range opts {
		o(cfg)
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
	pool, err := connect(ctx, dsn, defaultPoolSize)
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

// WithMinConns has Open open n connections before it returns, and the pool keep
// that many: the first calls then do not wait for connections to be opened,
// which under a burst of first transactions is when one that is slow to open
// costs a client most. Below zero: as many as the pool may hold. Zero, the
// default, opens them when first needed.
func WithMinConns(n int) Option { return func(s *Store) { s.minConns = n } }

// openAtStart opens the pool's minimum of connections at once, within ctx. One
// that cannot be opened is logged and left to the pool to open later.
func (s *Store) openAtStart(ctx context.Context) {
	n := int(s.pool.Config().MinConns)
	if n == 0 {
		return
	}
	conns := make(chan *pgxpool.Conn, n)
	errs := make(chan error, n)
	for range n {
		go func() {
			c, err := s.pool.Acquire(ctx)
			if err != nil {
				errs <- err
				return
			}
			conns <- c
		}()
	}
	failed, first := 0, error(nil)
	for range n {
		select {
		case c := <-conns:
			defer c.Release()
		case err := <-errs:
			if failed++; first == nil {
				first = err
			}
		}
	}
	if failed > 0 {
		log.Printf("pin store: %d of %d connections could not be opened at start and are left for later: %v", failed, n, wrap(first))
	}
}

// Open opens an initialised store. It never creates one. A pin is held for at
// least minHold after its last completed write. now may be nil.
//
// It refuses a server with synchronous_commit or fsync off: a pin that a crash
// can forget is not a pin.
func Open(ctx context.Context, dsn string, minHold time.Duration, now func() time.Time, opts ...Option) (*Store, error) {
	s := &Store{holder: pin.NewHolderID(), minHold: minHold, now: now, timeout: DefaultTimeout, completeFlushers: DefaultCompleteFlushers, beginFlushers: DefaultBeginFlushers, directCalls: autoDirectCalls, poolSize: defaultPoolSize, maxSkew: DefaultMaxClockSkew, wallClock: now == nil, wall: time.Now, opened: time.Now().UnixNano()}
	for _, o := range opts {
		o(s)
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	pool, err := connect(ctx, dsn, s.poolSize, func(c *pgxpool.Config) {
		if s.minConns != 0 {
			c.MinConns = c.MaxConns
			if s.minConns > 0 {
				c.MinConns = min(int32(s.minConns), c.MaxConns)
			}
		}
	})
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
	case v < schemaVersion:
		err = fmt.Errorf("pin store has schema version %d, this walpin wants %d: run `walpin store upgrade` first", v, schemaVersion)
	case v > schemaVersion:
		err = fmt.Errorf("%w: it has version %d, this walpin wants %d; upgrade walpin", ErrStoreNewer, v, schemaVersion)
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
	if err := s.checkClock(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	s.beat, err = connect(ctx, dsn, 1, func(c *pgxpool.Config) { c.MaxConns, c.MinConns = 1, 0 })
	if err != nil {
		pool.Close()
		return nil, err
	}
	s.startBatchers()
	s.openAtStart(ctx)
	return s, nil
}

// Close closes the connections. It waits no longer than the call timeout:
// tidying up a connection to a silent server can take much longer.
func (s *Store) Close() error {
	s.closeBatchers()
	closed := make(chan struct{})
	go func() {
		s.beat.Close()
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
func (s *Store) write(ctx context.Context, f func(pgx.Tx) error) error {
	return s.timed(ctx, func(ctx context.Context, q *pgxpool.Conn) (err error) {
		for range maxAttempts {
			err = pgx.BeginTxFunc(ctx, q, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, f)
			if !victim(err) {
				break
			}
			s.victims.Add(1)
		}
		return err
	})
}

// statement runs f, which sends one statement, as its own transaction: one
// round trip instead of four or more. Retried like write.
func (s *Store) statement(ctx context.Context, f func(context.Context, *pgxpool.Conn) error) error {
	return s.timed(ctx, func(ctx context.Context, q *pgxpool.Conn) (err error) {
		for range maxAttempts {
			err = f(ctx, q)
			if !victim(err) {
				break
			}
			s.victims.Add(1)
		}
		return err
	})
}

// victim says the server rolled the transaction back to break a deadlock or a
// serialization failure, so it may be run again.
func victim(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && (pe.Code == "40P01" || pe.Code == "40001")
}

func wrap(err error) error {
	switch {
	case err == nil, errors.Is(err, errHeld), errors.Is(err, errRetry), errors.Is(err, pin.ErrFenced),
		errors.Is(err, pin.ErrUnknownToken), errors.Is(err, pin.ErrDraining), errors.Is(err, pin.ErrNotCondemned),
		errors.Is(err, ErrRampPaused), errors.Is(err, ErrNoRamp):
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

// beginEpoch, in one statement: refuse a condemned holder, create the pin if
// there is none, read it, and record the transaction unless a drain is set.
// The statement before it in the same transaction (lockBegin) has taken the
// shared locks, so no drain can start and no pin be released meanwhile. The
// pin's row comes from the insert's RETURNING if this statement created it, or
// from the locking read if it was there before. No row means it changed under
// this statement; the caller tries again.
const beginEpochSQL = `WITH c AS (
  SELECT condemned FROM walpin_store.holders WHERE id = $3
), i AS (
  INSERT INTO walpin_store.pins (tenant, owner)
  SELECT $1, $2 WHERE NOT coalesce((SELECT condemned FROM c), false)
  ON CONFLICT (tenant) DO NOTHING
  RETURNING owner, drain_id, drain_until
), e AS (
  SELECT owner, drain_id, drain_until FROM walpin_store.pins WHERE tenant = $1
), p AS (
  SELECT * FROM i UNION ALL SELECT * FROM e
), n AS (
  INSERT INTO walpin_store.txns (tenant, holder, started)
  SELECT $1, $3, $4 FROM p
  WHERE p.drain_id = 0 AND NOT coalesce((SELECT condemned FROM c), false)
  RETURNING id
)
SELECT coalesce((SELECT condemned FROM c), false), p.owner IS NOT NULL, coalesce(p.owner, ''),
  coalesce(p.drain_id, 0), coalesce(p.drain_until, 0), (SELECT id FROM n), ` + epochColumns + `
FROM (SELECT 1) one LEFT JOIN p ON true`

// BeginEpoch implements pin.Epochal.
func (s *Store) BeginEpoch(ctx context.Context, tenant string, preferred pin.Cluster) (pin.Cluster, pin.Token, pin.Epoch, error) {
	for {
		var owner pin.Cluster
		var epoch pin.Epoch
		var id, expired int64
		now := s.now().UnixNano()
		r, err := s.beginOnce(ctx, tenant, preferred, now)
		owner, epoch, condemned, found := r.owner, r.epoch, r.condemned, r.found
		drain, until, tok := r.drain, r.until, r.tok
		expired = 0
		switch {
		case err != nil:
		case condemned:
			err = pin.ErrFenced
		case !found:
			err = errRetry
		case drain != 0 && now < until:
			err = errHeld
		case drain != 0:
			// Clearing it here would have upgraded a shared lock and invited
			// deadlocks, so it is done on its own.
			expired = drain
			err = errRetry
		case tok == nil:
			err = errors.New("pin store: no transaction recorded")
		default:
			id = *tok
		}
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

// deleteTxn matches the holder too: after a failover another proxy's record on
// the new server can have the same number.
func deleteTxn(ctx context.Context, q *pgxpool.Conn, holder pin.HolderID, tenant string, t pin.Token) error {
	id, part, ok := untoken(int64(t))
	if !ok {
		return pin.ErrUnknownToken
	}
	tag, err := q.Exec(ctx, deleteSQL(part), endMode, id, tenant, string(holder))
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
	return s.complete(ctx, tenant, t, v, false)
}

// completeOne is Complete as one statement of its own.
func (s *Store) completeOne(ctx context.Context, r *completeReq) error {
	return s.statement(ctx, func(ctx context.Context, q *pgxpool.Conn) error {
		if r.read {
			return deleteTxn(ctx, q, s.holder, r.tenant, pin.Token(r.id))
		}
		id, part, ok := untoken(r.id)
		if !ok {
			return pin.ErrUnknownToken
		}
		var deleted bool
		if err := q.QueryRow(ctx, completeSQL(part, partAt(r.now)), endMode, id, r.tenant, string(s.holder), r.lsn, r.now).Scan(&deleted); err != nil {
			return err
		}
		if !deleted {
			return pin.ErrUnknownToken
		}
		return nil
	})
}

// CompleteRead implements pin.Store.
func (s *Store) CompleteRead(ctx context.Context, tenant string, t pin.Token) error {
	return s.complete(ctx, tenant, t, 0, true)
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

// Release implements pin.Store. It works through the pins in tenant order, a
// chunk per transaction, so that it never holds more than releaseChunk
// advisory locks; a chunk that fails leaves the ones before it released.
func (s *Store) Release(ctx context.Context, owner pin.Cluster, confirmed pin.LSN) (n int, err error) {
	v, err := toInt(confirmed)
	if err != nil {
		return 0, err
	}
	s.rotate(ctx)
	after, more := "", true
	for more {
		var got int
		next := after
		err = s.write(ctx, func(tx pgx.Tx) error {
			got, more = 0, false
			now := s.now()
			where := "owner = $1 AND lsn <= $2 AND last_write <= $3 AND (drain_id = 0 OR drain_until <= $4) AND " + idle + " AND " + noneAhead
			args := []any{string(owner), v, now.Add(-s.minHold).UnixNano(), now.UnixNano()}
			// The planner's settings of the listing, for the same reason: with
			// statistics taken while a table was empty it would sort all of a
			// tenant's positions for each pin instead of taking the highest
			// from the index.
			if _, err := tx.Exec(ctx, listSettings); err != nil {
				return err
			}
			// A pin someone is using is skipped: it is not releasable anyway.
			rows, err := tx.Query(ctx, "SELECT tenant FROM walpin_store.pins WHERE "+where+
				" AND tenant > $5 ORDER BY tenant LIMIT $6 FOR UPDATE SKIP LOCKED", append(args, after, releaseChunk)...)
			if err != nil {
				return err
			}
			locked, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil || len(locked) == 0 {
				return err
			}
			more, next = len(locked) == releaseChunk, locked[len(locked)-1]
			// And the tenants no Begin is under way for. One that is, is skipped.
			rows, err = tx.Query(ctx, tryPins, locked)
			if err != nil {
				return err
			}
			if locked, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || len(locked) == 0 {
				return err
			}
			if _, err := tx.Exec(ctx, mayDrop); err != nil {
				return err
			}
			// Checked again: this statement sees transactions that began while the
			// first one was running.
			tag, err := tx.Exec(ctx, "DELETE FROM walpin_store.pins WHERE "+where+" AND tenant = ANY($5)", append(args, locked)...)
			got = int(tag.RowsAffected())
			return err
		})
		if err != nil {
			return n, err
		}
		n, after = n+got, next
	}
	return n, nil
}

// lockPin waits for the Begins under way for a tenant and takes FOR UPDATE on
// its pin, if it has one.
func lockPin(ctx context.Context, tx pgx.Tx, tenant string) (owner pin.Cluster, drain, until int64, ok bool, err error) {
	if _, err := tx.Exec(ctx, lockPinExclusive, tenant); err != nil {
		return "", 0, 0, false, err
	}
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
		if _, err := tx.Exec(ctx, mayDrop); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, "DELETE FROM walpin_store.pins WHERE tenant = $1 AND drain_id = $2 AND drain_until > $3 AND lsn <= $4 AND "+idle+" AND "+noneAheadOf4,
			tenant, int64(id), s.now().UnixNano(), v)
		done = tag.RowsAffected() == 1
		return err
	})
	return done && err == nil, err
}

// InFlight implements pin.Busy.
func (s *Store) InFlight(ctx context.Context, tenant string) (n int, err error) {
	err = s.timed(ctx, func(ctx context.Context, q *pgxpool.Conn) error {
		return q.QueryRow(ctx, "SELECT count(*) FROM walpin_store.inflight WHERE tenant = $1", tenant).Scan(&n)
	})
	return n, err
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
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var server int64
	t0 := s.wall()
	err := s.beat.QueryRow(ctx, "INSERT INTO walpin_store.holders AS h (id, until, version) VALUES ($1, $2, $3)"+
		" ON CONFLICT (id) DO UPDATE SET until = excluded.until WHERE NOT h.condemned RETURNING "+serverClock,
		string(s.holder), s.now().Add(ttl).UnixNano(), walpin.Version).Scan(&server)
	if errors.Is(err, pgx.ErrNoRows) {
		return pin.ErrFenced
	}
	if err == nil {
		s.noteClock(t0, s.wall(), server)
		s.noteHealth(ctx)
	}
	return wrap(err)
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
		// Wait for the Begins these holders have under way: the next ones see
		// the holder condemned.
		if _, err := tx.Exec(ctx, lockHoldersExclusive, expired); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, mayDrop); err != nil {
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
			" (SELECT tenant FROM walpin_store.inflight WHERE holder = $1) ORDER BY p.tenant FOR UPDATE", string(holder))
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
		for _, table := range []string{"txns", "txns_0", "txns_1", "txns_2"} {
			tag, err := tx.Exec(ctx, "DELETE FROM walpin_store."+table+" WHERE holder = $1", string(holder))
			if err != nil {
				return err
			}
			n += int(tag.RowsAffected())
		}
		_, err = tx.Exec(ctx, "UPDATE walpin_store.holders SET reaped = true WHERE id = $1", string(holder))
		return err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// Snapshot implements pin.Inspector. It reads one consistent view.
//
// It runs often (every metrics scrape, walpin status, the runner before it
// starts drains) and holds a lock on every record table while it does, which
// keeps the runner from emptying them. So its statements read through an
// index or go over a table once: see listPinsSQL and listInFlightSQL.
func (s *Store) Snapshot(ctx context.Context) (snap pin.Snapshot, err error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err = pgx.BeginTxFunc(ctx, s.pool, opts, func(tx pgx.Tx) error {
		snap = pin.Snapshot{}
		now := s.now().UnixNano()
		if _, err := tx.Exec(ctx, listSettings); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, listPinsSQL)
		if err != nil {
			return err
		}
		var p pin.PinInfo
		var lsn, last, drain, until int64
		if _, err := pgx.ForEachRow(rows, []any{&p.Tenant, &p.Owner, &lsn, &last, &drain, &until}, func() error {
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
		type count struct {
			n     int
			began int64
		}
		byTenant, byHolder := map[string]int{}, map[string]count{}
		rows, err = tx.Query(ctx, listInFlightSQL)
		if err != nil {
			return err
		}
		var forHolder bool
		var tenant, holder *string
		var n, began int64
		if _, err := pgx.ForEachRow(rows, []any{&forHolder, &tenant, &holder, &n, &began}, func() error {
			switch {
			case forHolder && holder != nil:
				byHolder[*holder] = count{int(n), began}
			case !forHolder && tenant != nil:
				byTenant[*tenant] = int(n)
			}
			return nil
		}); err != nil {
			return err
		}
		for i := range snap.Pins {
			snap.Pins[i].InFlight = byTenant[snap.Pins[i].Tenant]
		}
		rows, err = tx.Query(ctx, "SELECT h.id, h.until, h.condemned, h.reaped, h.version FROM walpin_store.holders h ORDER BY h.until DESC")
		if err != nil {
			return err
		}
		var h pin.HolderInfo
		var id string
		_, err = pgx.ForEachRow(rows, []any{&id, &until, &h.Condemned, &h.Reaped, &h.Version}, func() error {
			q := h
			c := byHolder[id]
			q.InFlight = c.n
			if c.began != 0 {
				q.OldestBegan = time.Unix(0, c.began)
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
