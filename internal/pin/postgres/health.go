package postgres

import (
	"context"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// HealthSQL reads, on the store server, what keeps vacuum from cleaning the
// store's tables, and how much there is to clean:
//
//   - the age in seconds of the oldest snapshot held by another session, and
//     who holds it (zero and empty if none, or if this role may not see other
//     sessions: that needs pg_monitor or a superuser);
//   - the age in seconds of the oldest prepared transaction;
//   - dead and live rows of the pin table, as of the last statistics report.
//
// Every transaction updates or locks a pin row. While a snapshot is held,
// vacuum may not remove the dead versions those updates leave, each call has
// to step over more of them, and the store slows down: in a model run to 4 % of
// its rate (docs/design-inflight-records.md). The store's own transactions
// last milliseconds, so anything old here is somebody else's: a dump, a
// session left open in a transaction, a forgotten prepared transaction.
//
// The last three columns are the oldest row version horizon held from outside
// a session: by a replication slot, or by a standby that reports its queries
// (hot_standby_feedback). PostgreSQL gives no time for these, only the
// transaction id, so a running process times how long the same id stays held
// (heldFor); a single reading can only say how many transactions it is behind.
const HealthSQL = `WITH h AS (
  SELECT x, who, age(x) AS behind FROM (
    SELECT xmin AS x, 'replication slot ' || slot_name || CASE WHEN active THEN '' ELSE ' (inactive)' END AS who
      FROM pg_replication_slots WHERE xmin IS NOT NULL
    UNION ALL
    SELECT backend_xmin, 'standby ' || coalesce(nullif(application_name, ''), '?') || ' (hot_standby_feedback)'
      FROM pg_stat_replication WHERE backend_xmin IS NOT NULL) s
  ORDER BY 3 DESC LIMIT 1)
SELECT
  coalesce((SELECT extract(epoch FROM clock_timestamp() - min(xact_start)) FROM pg_stat_activity
            WHERE backend_xmin IS NOT NULL AND pid <> pg_backend_pid()), 0)::float8,
  coalesce((SELECT nullif(application_name, '') || ', ' FROM pg_stat_activity
            WHERE backend_xmin IS NOT NULL AND pid <> pg_backend_pid() AND xact_start IS NOT NULL ORDER BY xact_start LIMIT 1), '')
  || coalesce((SELECT 'user ' || usename || ', ' || state || ', pid ' || pid FROM pg_stat_activity
            WHERE backend_xmin IS NOT NULL AND pid <> pg_backend_pid() AND xact_start IS NOT NULL ORDER BY xact_start LIMIT 1), ''),
  coalesce((SELECT extract(epoch FROM clock_timestamp() - min(prepared)) FROM pg_prepared_xacts), 0)::float8,
  coalesce((SELECT n_dead_tup FROM pg_stat_user_tables WHERE schemaname = 'walpin_store' AND relname = 'pins'), 0)::bigint,
  coalesce((SELECT n_live_tup FROM pg_stat_user_tables WHERE schemaname = 'walpin_store' AND relname = 'pins'), 0)::bigint,
  coalesce((SELECT x::text FROM h), ''), coalesce((SELECT behind FROM h), 0)::bigint, coalesce((SELECT who FROM h), '')`

// Health is what HealthSQL returns.
type Health struct {
	OldestSnapshot time.Duration
	HeldBy         string
	OldestPrepared time.Duration
	PinsDead       int64
	PinsLive       int64
	// Xmin is the oldest transaction id a replication slot or a standby holds
	// vacuum back to ("" if none), XminBehind how many transactions ago that
	// is, XminBy who holds it. XminFor is how long the same id has been held,
	// which only a running process knows.
	Xmin       string
	XminBehind int64
	XminBy     string
	XminFor    time.Duration
}

// xminSlack is how far behind a slot or a standby may be without counting as
// holding anything: a standby reports its horizon every few seconds.
const xminSlack = 1000

// SnapshotWarn is how long a snapshot on the store server may be held before
// it is reported.
const SnapshotWarn = time.Minute

// Oldest returns the older of the snapshot and the prepared transaction, and
// words for which it is.
func (h Health) Oldest() (time.Duration, string) {
	if h.XminFor > h.OldestSnapshot && h.XminFor > h.OldestPrepared {
		return h.XminFor, h.XminBy
	}
	if h.OldestPrepared > h.OldestSnapshot {
		return h.OldestPrepared, "a prepared transaction"
	}
	who := "a session"
	if h.HeldBy != "" {
		who += " (" + h.HeldBy + ")"
	}
	return h.OldestSnapshot, who
}

// Problem says what is wrong, or "".
func (h Health) Problem() string {
	age, who := h.Oldest()
	if age < SnapshotWarn {
		if strings.Contains(h.XminBy, "(inactive)") && h.XminBehind > xminSlack {
			return fmt.Sprintf("%s on the pin store server holds vacuum back by %d transactions and nothing reads it: the pin table cannot be cleaned (%d dead rows for %d pins) and every transaction gets slower. Drop the slot or start its reader",
				h.XminBy, h.XminBehind, h.PinsDead, h.PinsLive)
		}
		return ""
	}
	return fmt.Sprintf("%s on the pin store server has held a snapshot for %v: vacuum cannot clean the pin table meanwhile (%d dead rows for %d pins) and every transaction gets slower until it ends. End it, or see pin-store.md",
		who, age.Round(time.Second), h.PinsDead, h.PinsLive)
}

// ScanHealth reads one row of HealthSQL.
func ScanHealth(scan func(dest ...any) error) (Health, error) {
	var h Health
	var snap, prep float64
	if err := scan(&snap, &h.HeldBy, &prep, &h.PinsDead, &h.PinsLive, &h.Xmin, &h.XminBehind, &h.XminBy); err != nil {
		return h, err
	}
	h.OldestSnapshot = time.Duration(snap * float64(time.Second))
	h.OldestPrepared = time.Duration(prep * float64(time.Second))
	return h, nil
}

// healthEvery is how often a running process reads the store's health.
const healthEvery = 10 * time.Second

type health struct {
	at, lastLog  atomic.Int64 // when read and when logged, UnixNano
	oldest, dead atomic.Int64 // nanoseconds; rows
	ok           atomic.Bool
	xmin         xminWatch
}

// xminWatch times how long a slot or a standby has held the same transaction id.
type xminWatch struct {
	mu    sync.Mutex
	xmin  string
	since time.Time
}

// held returns how long xmin has been the held id. An id that is not behind by
// more than xminSlack holds nothing worth timing.
func (w *xminWatch) held(xmin string, behind int64, now time.Time) time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	if xmin == "" || behind <= xminSlack {
		w.xmin = ""
		return 0
	}
	if xmin != w.xmin {
		w.xmin, w.since = xmin, now
	}
	return now.Sub(w.since)
}

// noteHealth reads the store's health after a heartbeat, at most every
// healthEvery, keeps it for the metrics and logs a problem once a minute. A
// failure to read it is not an error of the heartbeat.
func (s *Store) noteHealth(ctx context.Context) {
	now := s.wall().UnixNano()
	last := s.health.at.Load()
	if now-last < int64(healthEvery) || !s.health.at.CompareAndSwap(last, now) {
		return
	}
	h, err := ScanHealth(s.beat.QueryRow(ctx, HealthSQL).Scan)
	if err != nil {
		s.health.ok.Store(false)
		return
	}
	h.XminFor = s.health.xmin.held(h.Xmin, h.XminBehind, time.Unix(0, now))
	age, _ := h.Oldest()
	s.health.oldest.Store(int64(age))
	s.health.dead.Store(h.PinsDead)
	s.health.ok.Store(true)
	if p := h.Problem(); p != "" {
		if l := s.health.lastLog.Load(); now-l >= int64(time.Minute) && s.health.lastLog.CompareAndSwap(l, now) {
			log.Print("pin store: ", p)
		}
	}
}

// StartupProblem reads the store's health once and says what is wrong, "" if
// nothing or if it could not be read. For a line in the log when a proxy or a
// runner starts: a session that is already holding a snapshot then will slow
// this store down from its first transaction.
func (s *Store) StartupProblem(ctx context.Context) string {
	h, err := s.Health(ctx)
	if err != nil {
		return ""
	}
	return h.Problem()
}

// Health reads the store server's health now.
func (s *Store) Health(ctx context.Context) (Health, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	return ScanHealth(s.beat.QueryRow(ctx, HealthSQL).Scan)
}

func (s *Store) writeHealthMetrics(w io.Writer) {
	if !s.health.ok.Load() {
		return
	}
	fmt.Fprintln(w, "# HELP walpin_store_oldest_snapshot_seconds Age of the oldest snapshot held on the pin store server by another session, a prepared transaction, a replication slot or a standby's query. While one is held vacuum cannot clean the store's tables and the store slows down. 0 if none, or if this role cannot see other sessions.")
	fmt.Fprintln(w, "# TYPE walpin_store_oldest_snapshot_seconds gauge")
	fmt.Fprintf(w, "walpin_store_oldest_snapshot_seconds %.3f\n", time.Duration(s.health.oldest.Load()).Seconds())
	fmt.Fprintln(w, "# HELP walpin_store_pins_dead_rows Dead rows of the pin table that vacuum has not removed yet, as of the server's last statistics report.")
	fmt.Fprintln(w, "# TYPE walpin_store_pins_dead_rows gauge")
	fmt.Fprintf(w, "walpin_store_pins_dead_rows %d\n", s.health.dead.Load())
}
