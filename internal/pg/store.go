package pg

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/apjapj/walpin/internal/pin"
)

// RecordStore records the pin store's epoch on both clusters. Both claim it
// before either lets it run: until then nothing runs under a newer timeline, so
// it cannot diverge from what an older store still allows on the other cluster.
// It returns pin.ErrStaleStore if either cluster has seen a newer or another
// store.
func (c *Clusters) RecordStore(ctx context.Context, e pin.Epoch) error {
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
	for _, cl := range []pin.Cluster{pin.Blue, pin.Green} {
		if _, err := c.pools[cl].Exec(ctx, "SELECT walpin.settle_store($1, $2)", e.System, e.Timeline); err != nil {
			errs = append(errs, fmt.Errorf("%s: settling the pin store: %w", cl, err))
		}
	}
	return errors.Join(errs...)
}

// StoreRecord reads what a cluster has recorded about the pin store, and how
// many connections are still entered under a timeline lower than the one given.
func (c *Clusters) StoreRecord(ctx context.Context, cluster pin.Cluster, timeline int32) (pin.StoreRecord, error) {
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
