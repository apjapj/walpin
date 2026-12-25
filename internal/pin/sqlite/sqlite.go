// Package sqlite is a pin.Store kept in a SQLite file, shared by processes on
// one host. The file must be on a local filesystem.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	_ "modernc.org/sqlite" // driver
)

const (
	schemaVersion = 2
	drainPoll     = 5 * time.Millisecond
)

const schema = `
CREATE TABLE meta (version INTEGER NOT NULL);
CREATE TABLE pins (
	tenant      TEXT PRIMARY KEY,
	owner       TEXT NOT NULL CHECK (owner IN ('blue', 'green')),
	lsn         INTEGER NOT NULL DEFAULT 0,
	last_write  INTEGER NOT NULL DEFAULT 0,
	drain_id    INTEGER NOT NULL DEFAULT 0,
	drain_until INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE txns (
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	tenant  TEXT NOT NULL REFERENCES pins (tenant),
	holder  TEXT NOT NULL,
	started INTEGER NOT NULL
);
CREATE TABLE holders (
	id        TEXT PRIMARY KEY,
	until     INTEGER NOT NULL,
	condemned INTEGER NOT NULL DEFAULT 0,
	reaped    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX txns_tenant ON txns (tenant);
`

// Store is a SQLite-backed pin.Store.
type Store struct {
	db      *sql.DB
	holder  pin.HolderID
	minHold time.Duration
	now     func() time.Time

	gate     *gate
	lastWarn time.Time // when a slow write was last logged; only the writer goroutine uses it
	jobs     chan *job
	stop     chan struct{}
	finished chan struct{}
	closing  sync.Once
}

var _ pin.Store = (*Store)(nil)

func open(path, mode string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	q := url.Values{
		"mode":    {mode},
		"_txlock": {"immediate"},
		// busy_timeout comes first so that the other pragmas wait for locks.
		"_pragma": {"busy_timeout(5000)", "journal_mode(WAL)", "synchronous(FULL)", "foreign_keys(1)"},
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: abs, RawQuery: q.Encode()}).String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// Init creates a new, empty pin file. It fails if anything exists at path.
//
// An empty store says that no tenant is pinned. Only initialise one when
// replication has caught up in both directions and no earlier writer is still
// running.
func Init(ctx context.Context, path string) (err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	db, err := open(path, "rw")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO meta VALUES (?)", schemaVersion); err != nil {
		return err
	}
	return tx.Commit()
}

// Open opens an initialised pin file. It never creates one: a missing or empty
// file is an error, not an empty set of pins. A pin is held for at least minHold
// after its last completed write. now may be nil.
func Open(ctx context.Context, path string, minHold time.Duration, now func() time.Time) (*Store, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("pin store: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, fmt.Errorf("pin store %s is not initialised: %w", path, fs.ErrInvalid)
	}
	db, err := open(path, "rw")
	if err != nil {
		return nil, err
	}
	var v int
	if err := db.QueryRowContext(ctx, "SELECT version FROM meta").Scan(&v); err != nil {
		db.Close()
		return nil, fmt.Errorf("pin store %s: %w", path, err)
	}
	if v < schemaVersion {
		db.Close()
		return nil, fmt.Errorf("pin store %s has schema version %d, this walpin wants %d: run `walpin store upgrade` first", path, v, schemaVersion)
	}
	if v > schemaVersion {
		db.Close()
		return nil, fmt.Errorf("%w: %s has version %d, this walpin wants %d; upgrade walpin", ErrStoreNewer, path, v, schemaVersion)
	}
	if now == nil {
		now = time.Now
	}
	g, err := openGate(path)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("pin store: %w", err)
	}
	s := &Store{db: db, gate: g, holder: pin.NewHolderID(), minHold: minHold, now: now,
		jobs: make(chan *job), stop: make(chan struct{}), finished: make(chan struct{})}
	go s.writer()
	return s, nil
}

// Close closes the file.
func (s *Store) Close() error {
	s.closing.Do(func() { close(s.stop) })
	<-s.finished
	return errors.Join(s.db.Close(), s.gate.close())
}

// job is one write waiting for the batch writer.
type job struct {
	ctx  context.Context
	f    func(*sql.Tx) error
	done chan error
}

// write runs f in a transaction that holds the write lock from the start.
//
// ctx decides only whether the write is still wanted when its turn comes. f must
// not pass it to a statement: SQLite answers an interrupted write by rolling back
// the whole transaction, which here holds other callers' writes too.
//
// Writes that arrive while another is committing are batched into one SQLite
// transaction, so they share a single sync to disk (group commit). Each f runs
// in its own savepoint: an f that fails is undone alone, and write returns
// only after the batch it belongs to is durable.
func (s *Store) write(ctx context.Context, f func(*sql.Tx) error) error {
	j := &job{ctx: ctx, f: f, done: make(chan error, 1)}
	select {
	case s.jobs <- j:
	case <-s.stop:
		return errors.New("pin store: closed")
	case <-ctx.Done():
		return fmt.Errorf("pin store: %w", ctx.Err())
	}
	// Once queued the write may still run, so wait for its result.
	return <-j.done
}

// maxBatch bounds how many writes share one commit.
const maxBatch = 256

func (s *Store) writer() {
	defer close(s.finished)
	for {
		var batch []*job
		select {
		case j := <-s.jobs:
			batch = append(batch, j)
		case <-s.stop:
			return
		}
	fill:
		for len(batch) < maxBatch {
			select {
			case j := <-s.jobs:
				batch = append(batch, j)
			default:
				break fill
			}
		}
		s.commit(batch)
	}
}

func (s *Store) commit(batch []*job) {
	results := make([]error, len(batch))
	fail := func(err error) {
		for _, j := range batch {
			j.done <- err
		}
	}
	waitStart := time.Now()
	if err := s.gate.enter(); err != nil {
		fail(fmt.Errorf("pin store: %w", err))
		return
	}
	defer s.gate.leave()
	tx, err := s.db.BeginTx(context.Background(), nil)
	s.warnSlow(time.Since(waitStart))
	if err != nil {
		fail(fmt.Errorf("pin store: %w", err))
		return
	}
	defer tx.Rollback()
	for i, j := range batch {
		if err := j.ctx.Err(); err != nil {
			results[i] = fmt.Errorf("pin store: %w", err)
			continue
		}
		if _, err := tx.Exec("SAVEPOINT w"); err != nil {
			fail(fmt.Errorf("pin store: %w", err))
			return
		}
		if err := j.f(tx); err != nil {
			results[i] = err
			if _, rerr := tx.Exec("ROLLBACK TO w"); rerr != nil {
				fail(fmt.Errorf("pin store: %w", rerr))
				return
			}
		}
		if _, err := tx.Exec("RELEASE w"); err != nil {
			fail(fmt.Errorf("pin store: %w", err))
			return
		}
	}
	if err := tx.Commit(); err != nil {
		fail(fmt.Errorf("pin store: %w", err))
		return
	}
	for i, j := range batch {
		j.done <- results[i]
	}
}

// slowWait is how long a write may wait for the file before it is logged.
const slowWait = 500 * time.Millisecond

// warnSlow logs, at most every 10 seconds, that this process waited a long time
// for the pin file's write lock. Another process is writing a lot: with the
// 5 second busy timeout a longer wait fails. Heavy write load is where a
// PostgreSQL store, which many writers can share, is the better choice.
func (s *Store) warnSlow(wait time.Duration) {
	if wait < slowWait || time.Since(s.lastWarn) < 10*time.Second {
		return
	}
	s.lastWarn = time.Now()
	log.Printf("pin store: waited %v for the SQLite write lock; the file is busy (consider the PostgreSQL pin store)", wait.Round(time.Millisecond))
}

var errHeld = errors.New("held by drain")

// Begin implements pin.Store.
func (s *Store) Begin(ctx context.Context, tenant string, preferred pin.Cluster) (pin.Cluster, pin.Token, error) {
	for {
		var owner pin.Cluster
		var token pin.Token
		err := s.write(ctx, func(tx *sql.Tx) error {
			now := s.now().UnixNano()
			if err := s.refuseCondemned(tx); err != nil {
				return err
			}
			if _, err := tx.Exec("INSERT INTO pins (tenant, owner) VALUES (?, ?) ON CONFLICT (tenant) DO NOTHING",
				tenant, string(preferred)); err != nil {
				return err
			}
			var drain, until int64
			if err := tx.QueryRow("SELECT owner, drain_id, drain_until FROM pins WHERE tenant = ?",
				tenant).Scan(&owner, &drain, &until); err != nil {
				return err
			}
			if drain != 0 && now < until {
				return errHeld
			}
			if drain != 0 {
				if _, err := tx.Exec("UPDATE pins SET drain_id = 0 WHERE tenant = ?", tenant); err != nil {
					return err
				}
			}
			res, err := tx.Exec("INSERT INTO txns (tenant, holder, started) VALUES (?, ?, ?)", tenant, string(s.holder), now)
			if err != nil {
				return err
			}
			id, err := res.LastInsertId()
			token = pin.Token(id)
			return err
		})
		switch {
		case err == nil:
			return owner, token, nil
		case !errors.Is(err, errHeld):
			return "", 0, err
		}
		select {
		case <-time.After(drainPoll):
		case <-ctx.Done():
			return "", 0, fmt.Errorf("waiting for drain of %q: %w", tenant, ctx.Err())
		}
	}
}

func (s *Store) finish(ctx context.Context, tenant string, t pin.Token, after func(*sql.Tx) error) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec("DELETE FROM txns WHERE id = ? AND tenant = ?", int64(t), tenant)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return pin.ErrUnknownToken
		}
		return after(tx)
	})
}

func toInt(lsn pin.LSN) (int64, error) {
	if uint64(lsn) > math.MaxInt64 {
		return 0, fmt.Errorf("LSN %d is too large to store", lsn)
	}
	return int64(lsn), nil
}

// Complete implements pin.Store.
func (s *Store) Complete(ctx context.Context, tenant string, t pin.Token, lsn pin.LSN) error {
	v, err := toInt(lsn)
	if err != nil {
		return err
	}
	return s.finish(ctx, tenant, t, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE pins SET lsn = max(lsn, ?), last_write = ? WHERE tenant = ?",
			v, s.now().UnixNano(), tenant)
		return err
	})
}

// CompleteRead implements pin.Store.
func (s *Store) CompleteRead(ctx context.Context, tenant string, t pin.Token) error {
	return s.finish(ctx, tenant, t, func(*sql.Tx) error { return nil })
}

const idle = "NOT EXISTS (SELECT 1 FROM txns WHERE txns.tenant = pins.tenant)"

func (s *Store) exec(ctx context.Context, query string, args ...any) (n int64, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec(query, args...)
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// Release implements pin.Store.
func (s *Store) Release(ctx context.Context, owner pin.Cluster, confirmed pin.LSN) (int, error) {
	v, err := toInt(confirmed)
	if err != nil {
		return 0, err
	}
	now := s.now()
	n, err := s.exec(ctx, "DELETE FROM pins WHERE owner = ? AND lsn <= ? AND last_write <= ?"+
		" AND (drain_id = 0 OR drain_until <= ?) AND "+idle,
		string(owner), v, now.Add(-s.minHold).UnixNano(), now.UnixNano())
	return int(n), err
}

// StartDrain implements pin.Store.
func (s *Store) StartDrain(ctx context.Context, tenant string, lease time.Duration) (id pin.DrainID, owner pin.Cluster, pinned bool, err error) {
	next := rand.Int64N(math.MaxInt64-1) + 1
	err = s.write(ctx, func(tx *sql.Tx) error {
		now := s.now()
		var drain, until int64
		err := tx.QueryRow("SELECT owner, drain_id, drain_until FROM pins WHERE tenant = ?",
			tenant).Scan(&owner, &drain, &until)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		pinned = true
		if drain != 0 && now.UnixNano() < until {
			return pin.ErrDraining
		}
		_, err = tx.Exec("UPDATE pins SET drain_id = ?, drain_until = ? WHERE tenant = ?",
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
func (s *Store) FinishDrain(ctx context.Context, tenant string, id pin.DrainID, confirmed pin.LSN) (bool, error) {
	v, err := toInt(confirmed)
	if err != nil {
		return false, err
	}
	n, err := s.exec(ctx, "DELETE FROM pins WHERE tenant = ? AND drain_id = ? AND drain_until > ? AND lsn <= ? AND "+idle,
		tenant, int64(id), s.now().UnixNano(), v)
	return n == 1, err
}

// CancelDrain implements pin.Store.
func (s *Store) CancelDrain(ctx context.Context, tenant string, id pin.DrainID) error {
	_, err := s.exec(ctx, "UPDATE pins SET drain_id = 0 WHERE tenant = ? AND drain_id = ?", tenant, int64(id))
	return err
}

// InFlight implements pin.Busy.
func (s *Store) InFlight(ctx context.Context, tenant string) (n int, err error) {
	if err = s.db.QueryRowContext(ctx, "SELECT count(*) FROM txns WHERE tenant = ?", tenant).Scan(&n); err != nil {
		err = fmt.Errorf("pin store: %w", err)
	}
	return n, err
}

// Holder implements pin.Store.
func (s *Store) Holder() pin.HolderID { return s.holder }

func (s *Store) refuseCondemned(tx *sql.Tx) error {
	var condemned bool
	err := tx.QueryRow("SELECT condemned FROM holders WHERE id = ?", string(s.holder)).Scan(&condemned)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	case condemned:
		return pin.ErrFenced
	}
	return nil
}

// Heartbeat implements pin.Store.
func (s *Store) Heartbeat(ctx context.Context, ttl time.Duration) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := s.refuseCondemned(tx); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO holders (id, until) VALUES (?, ?)"+
			" ON CONFLICT (id) DO UPDATE SET until = excluded.until",
			string(s.holder), s.now().Add(ttl).UnixNano())
		return err
	})
}

// Condemn implements pin.Store.
func (s *Store) Condemn(ctx context.Context) (out []pin.HolderID, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE holders SET condemned = 1 WHERE until <= ?", s.now().UnixNano()); err != nil {
			return err
		}
		rows, err := tx.Query("SELECT id FROM holders WHERE condemned = 1 AND reaped = 0")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			out = append(out, pin.HolderID(id))
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Reap implements pin.Store.
func (s *Store) Reap(ctx context.Context, holder pin.HolderID, at map[pin.Cluster]pin.LSN) (int, error) {
	n := 0
	err := s.write(ctx, func(tx *sql.Tx) error {
		var condemned bool
		err := tx.QueryRow("SELECT condemned FROM holders WHERE id = ?", string(holder)).Scan(&condemned)
		if errors.Is(err, sql.ErrNoRows) || err == nil && !condemned {
			return pin.ErrNotCondemned
		}
		if err != nil {
			return err
		}
		type record struct {
			tenant string
			owner  pin.Cluster
		}
		var records []record
		rows, err := tx.Query("SELECT txns.tenant, pins.owner FROM txns JOIN pins USING (tenant) WHERE holder = ?", string(holder))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r record
			if err := rows.Scan(&r.tenant, &r.owner); err != nil {
				return err
			}
			records = append(records, r)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, r := range records {
			lsn, ok := at[r.owner]
			if !ok {
				return fmt.Errorf("no position for %s", r.owner)
			}
			v, err := toInt(lsn)
			if err != nil {
				return err
			}
			if _, err := tx.Exec("UPDATE pins SET lsn = max(lsn, ?), last_write = ? WHERE tenant = ?",
				v, s.now().UnixNano(), r.tenant); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("DELETE FROM txns WHERE holder = ?", string(holder)); err != nil {
			return err
		}
		n = len(records)
		_, err = tx.Exec("UPDATE holders SET reaped = 1 WHERE id = ?", string(holder))
		return err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

var _ pin.Inspector = (*Store)(nil)

// Snapshot implements pin.Inspector. It reads one consistent view.
func (s *Store) Snapshot(ctx context.Context) (snap pin.Snapshot, err error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return snap, fmt.Errorf("pin store: %w", err)
	}
	defer tx.Rollback()
	now := s.now()
	rows, err := tx.QueryContext(ctx, `SELECT p.tenant, p.owner, p.lsn, p.last_write, p.drain_id, p.drain_until,
		(SELECT count(*) FROM txns t WHERE t.tenant = p.tenant) FROM pins p ORDER BY p.tenant`)
	if err != nil {
		return snap, err
	}
	defer rows.Close()
	for rows.Next() {
		var p pin.PinInfo
		var lsn, last, drain, until int64
		if err := rows.Scan(&p.Tenant, &p.Owner, &lsn, &last, &drain, &until, &p.InFlight); err != nil {
			return snap, err
		}
		p.LSN = pin.LSN(lsn)
		if last != 0 {
			p.LastWrite = time.Unix(0, last)
		}
		if drain != 0 && until > now.UnixNano() {
			p.DrainUntil = time.Unix(0, until)
		}
		snap.Pins = append(snap.Pins, p)
	}
	if err := rows.Err(); err != nil {
		return snap, err
	}
	hrows, err := tx.QueryContext(ctx, `SELECT h.id, h.until, h.condemned, h.reaped,
		(SELECT count(*) FROM txns t WHERE t.holder = h.id),
		(SELECT coalesce(min(started), 0) FROM txns t WHERE t.holder = h.id) FROM holders h ORDER BY h.until DESC`)
	if err != nil {
		return snap, err
	}
	defer hrows.Close()
	for hrows.Next() {
		var h pin.HolderInfo
		var id string
		var until, began int64
		if err := hrows.Scan(&id, &until, &h.Condemned, &h.Reaped, &h.InFlight, &began); err != nil {
			return snap, err
		}
		h.ID, h.Until = pin.HolderID(id), time.Unix(0, until)
		if began != 0 {
			h.OldestBegan = time.Unix(0, began)
		}
		snap.Holders = append(snap.Holders, h)
	}
	return snap, hrows.Err()
}
