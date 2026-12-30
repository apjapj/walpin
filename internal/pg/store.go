package pg

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/apjapj/walpin/internal/pin"
)

// RecordStore records the pin store's epoch on both clusters. Both claim it
// before either lets it run: until then nothing runs under a newer timeline, so
// it cannot diverge from what an older store still allows on the other cluster.
// It returns pin.ErrStaleStore if either cluster has seen a newer or another
// store.
//
// Before a newer timeline is let run for the first time, each cluster must have
// confirmed everything the other held once no transaction of the older one was
// left. A newer store may lack the pins and positions of transactions that the
// old one recorded after the promotion. Until then nothing is settled, and the
// next call tries again.
func (c *Clusters) RecordStore(ctx context.Context, e pin.Epoch) error {
	// Two waits for locks, one for replication, and statements on both clusters.
	ctx, cancel := context.WithTimeout(ctx, 2*c.timeout+3*c.lock)
	defer cancel()
	var errs []error
	for _, cl := range []pin.Cluster{pin.Blue, pin.Green} {
		_, err := c.pools[cl].Exec(ctx, "SELECT walpin.claim_store($1, $2)", e.System, e.Timeline)
		var pe *pgconn.PgError
		switch {
		case errors.As(err, &pe) && strings.Contains(pe.Message, pin.ErrStaleStore.Error()):
			return fmt.Errorf("%s: timeline %d: %w", cl, e.Timeline, pin.ErrStaleStore)
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: recording the pin store: %w", cl, err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	// Both are awaited before either is settled: a transaction of the old store
	// on one cluster must have ended before the new store runs on the other.
	for _, cl := range []pin.Cluster{pin.Blue, pin.Green} {
		err := pgx.BeginFunc(ctx, c.pools[cl], func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT set_config('lock_timeout', $1, true)", fmt.Sprintf("%dms", c.lock.Milliseconds())); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "SELECT walpin.await_store($1)", e.Timeline)
			return err
		})
		if err != nil {
			return fmt.Errorf("%s: waiting for transactions of the old pin store: %w", cl, err)
		}
	}
	if !c.Settled(ctx, e) {
		if err := c.awaitReplication(ctx, e); err != nil {
			return err
		}
	}
	for _, cl := range []pin.Cluster{pin.Blue, pin.Green} {
		if _, err := c.pools[cl].Exec(ctx, "SELECT walpin.settle_store($1, $2)", e.System, e.Timeline); err != nil {
			errs = append(errs, fmt.Errorf("%s: settling the pin store: %w", cl, err))
		}
	}
	return errors.Join(errs...)
}

// awaitReplication waits, up to the lock timeout, for both directions to reach
// the positions read at the first call for e. They are kept, so that a slow
// confirmation is not chasing a moving position.
func (c *Clusters) awaitReplication(ctx context.Context, e pin.Epoch) error {
	sides := []pin.Cluster{pin.Blue, pin.Green}
	if c.caughtUp.epoch != e {
		at := map[pin.Cluster]pin.LSN{}
		for _, cl := range sides {
			lsn, err := c.CurrentLSN(ctx, cl)
			if err != nil {
				return fmt.Errorf("%s: reading the position: %w", cl, err)
			}
			at[cl] = lsn
		}
		c.caughtUp.epoch, c.caughtUp.at = e, at
	}
	deadline := time.Now().Add(c.lock)
	for _, cl := range sides {
		for {
			lsn, err := c.Confirmed(ctx, cl)
			if err != nil {
				return fmt.Errorf("%s: waiting for replication: %w", cl, err)
			}
			if lsn >= c.caughtUp.at[cl] {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("%s: waiting for replication to reach %v after the pin store failover, confirmed %v (%s behind)", cl, c.caughtUp.at[cl], lsn, behind(c.caughtUp.at[cl]-lsn))
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	return nil
}

// Settled reports whether either cluster has let e run. Replication had then
// caught up.
func (c *Clusters) Settled(ctx context.Context, e pin.Epoch) bool {
	for _, cl := range []pin.Cluster{pin.Blue, pin.Green} {
		r, err := c.StoreRecord(ctx, cl, e.Timeline)
		if err == nil && r.Recorded && r.System == e.System && r.Settled >= e.Timeline {
			return true
		}
	}
	return false
}

// StoreRecord reads what a cluster has recorded about the pin store, and how
// many connections are still entered under a timeline lower than the one given.
func (c *Clusters) StoreRecord(ctx context.Context, cluster pin.Cluster, timeline int32) (pin.StoreRecord, error) {
	ctx, cancel := c.within(ctx, 0)
	defer cancel()
	r := pin.StoreRecord{Recorded: true}
	p := c.pools[cluster]
	err := p.QueryRow(ctx, "SELECT system, claimed, settled FROM walpin.store").Scan(&r.System, &r.Claimed, &r.Settled)
	if errors.Is(err, pgx.ErrNoRows) {
		return pin.StoreRecord{}, nil
	}
	if err != nil {
		return pin.StoreRecord{}, err
	}
	err = p.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND granted
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		AND classid = 2002873457 AND objid::bigint < $1`, int64(timeline)).Scan(&r.Older)
	return r, err
}

// behind writes a size of WAL for a log line.
func behind(n pin.LSN) string {
	if n < 1<<20 {
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d MB", n>>20)
}
