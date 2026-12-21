package check

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/pin/postgres"
)

// StoreCluster is the Cluster value of findings about the pin store.
const StoreCluster pin.Cluster = "store"

// Standby is one server streaming from a PostgreSQL pin store.
type Standby struct {
	Name, State, SyncState string
}

// StoreInfo is what walpin reads about a PostgreSQL pin store.
type StoreInfo struct {
	Epoch      pin.Epoch
	InRecovery bool
	SyncNames  string // synchronous_standby_names
	MinWALSize int64  // min_wal_size in bytes; 0 if not read
	Standbys   []Standby
	// Records is what each cluster has recorded about the store; a cluster that
	// could not be read is missing and has an entry in RecordErrs.
	Records    map[pin.Cluster]pin.StoreRecord
	RecordErrs map[pin.Cluster]error
	// Health is what holds vacuum back on the store server; HealthErr is set
	// if it could not be read.
	Health    postgres.Health
	HealthErr error
}

// ReadStore reads the server-side facts of a PostgreSQL pin store through a
// connection to it (the standbys list needs pg_monitor or a superuser to show).
func ReadStore(ctx context.Context, q Querier) (StoreInfo, error) {
	var info StoreInfo
	rows, err := q.Query(ctx, `SELECT pg_is_in_recovery(), current_setting('synchronous_standby_names'), pg_size_bytes(current_setting('min_wal_size'))`)
	if err != nil {
		return info, err
	}
	if rows.Next() {
		err = rows.Scan(&info.InRecovery, &info.SyncNames, &info.MinWALSize)
	}
	rows.Close()
	if err == nil {
		err = rows.Err()
	}
	if err != nil {
		return info, err
	}
	std, err := rowsOf[struct{ Name, State, Sync *string }](ctx, q,
		`SELECT application_name, state, sync_state FROM pg_stat_replication ORDER BY 1`)
	if err != nil {
		return info, err
	}
	for _, s := range std {
		info.Standbys = append(info.Standbys, Standby{deref(s.Name), deref(s.State), deref(s.Sync)})
	}
	hrows, err := q.Query(ctx, postgres.HealthSQL)
	if err == nil {
		if hrows.Next() {
			info.Health, err = postgres.ScanHealth(hrows.Scan)
		}
		hrows.Close()
		if err == nil {
			err = hrows.Err()
		}
	}
	info.HealthErr = err
	return info, nil
}

// JudgeStore turns what was read into findings. Results carry the cluster
// StoreCluster. It is the one place that decides what is a problem.
func JudgeStore(i StoreInfo) []Result {
	c := &collector{cl: StoreCluster}
	if i.InRecovery {
		c.add(Fail, "the store address reaches a standby (pg_is_in_recovery): it is read-only, so no transaction can start. Point -store-dsn at the primary, or list both with target_session_attrs=read-write")
	}
	c.add(OK, "PostgreSQL pin store: system %s, timeline %d", i.Epoch.System, i.Epoch.Timeline)
	for _, cl := range []pin.Cluster{pin.Blue, pin.Green} {
		if err := i.RecordErrs[cl]; err != nil {
			c.add(Warn, "what %s recorded about the store cannot be read: %v", cl, err)
			continue
		}
		r, ok := i.Records[cl]
		if !ok {
			continue
		}
		switch state := r.State(i.Epoch); {
		case state == "current":
			c.add(OK, "%s accepts this store (recorded timeline %d)", cl, r.Settled)
		case !r.Recorded:
			c.add(OK, "%s has not recorded a store yet (normal before the runner's first pass)", cl)
		case state == "out of date, refused":
			c.add(Fail, "%s refuses this store: it has seen a newer or a different one. Point the proxy at the current store, or if this is the right one see runbook-failover.md", cl)
		default:
			c.add(Warn, "%s: store %s", cl, state)
		}
	}
	switch {
	case len(i.Standbys) == 0:
		c.add(Warn, "no standby streams from the store (or this role cannot see pg_stat_replication): if the store fails, writes stop until it is back, and there is nothing to promote")
	default:
		sync := 0
		for _, s := range i.Standbys {
			if s.State != "streaming" {
				c.add(Warn, "standby %q is %s, not streaming", s.Name, s.State)
			}
			if s.SyncState == "sync" || s.SyncState == "quorum" {
				sync++
			}
		}
		switch {
		case strings.TrimSpace(i.SyncNames) == "":
			c.add(Warn, "the store's standby is asynchronous: after a failover the last pins may be missing (see pin-store.md, the asynchronous case)")
		case sync == 0:
			c.add(Fail, "synchronous_standby_names is %q but no standby is synchronous: every commit to the store waits", i.SyncNames)
		default:
			c.add(OK, "%d of %d standbys are synchronous", sync, len(i.Standbys))
		}
	}
	if i.MinWALSize > 0 && i.MinWALSize < smallMinWAL {
		c.add(OK, "note: the store's min_wal_size is %d MB. Each time the store has to make a new WAL file instead of reusing an old one, some transactions wait tens of milliseconds, more with a synchronous standby; 1GB or more keeps files for reuse (pin-store.md)", i.MinWALSize>>20)
	}
	switch age, who := i.Health.Oldest(); {
	case i.HealthErr != nil:
		c.add(Warn, "cannot see whether a snapshot is held open on the store server: %v", i.HealthErr)
	case i.Health.Problem() != "":
		c.add(Warn, "%s", i.Health.Problem())
	case i.Health.XminBehind > xminNote:
		c.add(OK, "%s holds vacuum back by %d transactions on the store server (normal if it moves on; a running proxy times it: walpin_store_oldest_snapshot_seconds); %d dead rows for %d pins", i.Health.XminBy, i.Health.XminBehind, i.Health.PinsDead, i.Health.PinsLive)
	case age > 0:
		c.add(OK, "the oldest snapshot on the store server is %v old (%s); %d dead rows for %d pins", age.Round(time.Second), who, i.Health.PinsDead, i.Health.PinsLive)
	default:
		c.add(OK, "no snapshot is held open on the store server (as far as this role can see); %d dead rows for %d pins", i.Health.PinsDead, i.Health.PinsLive)
	}
	return c.out
}

// smallMinWAL is the min_wal_size below which check adds a note.
const smallMinWAL = 1 << 30

// xminNote is how far behind a slot or standby must be for check to mention it.
const xminNote = 1000

// SQLiteStore reports on a SQLite pin store, which has no epoch or standby.
func SQLiteStore(path string) []Result {
	return []Result{{StoreCluster, OK, fmt.Sprintf("SQLite pin store %s: one host only, no standby (use PostgreSQL for several proxy hosts or a failover)", path)}}
}
