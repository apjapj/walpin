// Package pg talks to the two clusters: it reads replication positions for
// release and fences holders for the reaper.
package pg

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/apjapj/walpin/internal/obs"
	"github.com/apjapj/walpin/internal/pin"
)

// Config says how to reach the clusters.
type Config struct {
	// BlueDSN and GreenDSN are libpq connection strings or URLs.
	BlueDSN, GreenDSN string
	// Slots names, for each cluster, the replication slot on that cluster that
	// the other cluster's subscription uses. Defaults: from_blue, from_green.
	Slots map[pin.Cluster]string
	// LockTimeout bounds how long a fence waits for a holder's running
	// transactions before it fails. Default 2s.
	LockTimeout time.Duration
	// Timeout bounds each call to a cluster, the waits for locks apart, and
	// opening a connection unless the connection string sets connect_timeout:
	// a cluster or network that has stopped answering must not hold the
	// runner's pass, which has no deadline of its own. Default 5s.
	Timeout time.Duration
}

// DefaultTimeout bounds each call to a cluster unless Config.Timeout says
// otherwise.
const DefaultTimeout = 5 * time.Second

// Clusters implements release.Positions and reap.Fencer.
type Clusters struct {
	pools map[pin.Cluster]*pgxpool.Pool
	slots map[pin.Cluster]string
	lock  time.Duration
	// timeout bounds one call; see Config.Timeout.
	timeout time.Duration
	// caughtUp holds what replication must reach before a new pin store
	// timeline runs. Only the runner's pass uses it.
	caughtUp struct {
		epoch pin.Epoch
		at    map[pin.Cluster]pin.LSN
	}
}

// Open connects to both clusters and fails if either is unreachable.
func Open(ctx context.Context, cfg Config) (*Clusters, error) {
	c := &Clusters{
		pools: map[pin.Cluster]*pgxpool.Pool{},
		slots: map[pin.Cluster]string{pin.Blue: "from_blue", pin.Green: "from_green"},
		lock:  cfg.LockTimeout, timeout: cfg.Timeout,
	}
	if c.timeout <= 0 {
		c.timeout = DefaultTimeout
	}
	for k, v := range cfg.Slots {
		if v != "" {
			c.slots[k] = v
		}
	}
	if c.lock <= 0 {
		c.lock = 2 * time.Second
	}
	for cl, dsn := range map[pin.Cluster]string{pin.Blue: cfg.BlueDSN, pin.Green: cfg.GreenDSN} {
		pc, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			c.Close()
			return nil, fmt.Errorf("%s: %w", cl, errors.New("invalid connection string"))
		}
		pc.MaxConns = 4
		// The driver's own limit does not cover the name look-up.
		if pc.ConnConfig.ConnectTimeout == 0 {
			pc.ConnConfig.ConnectTimeout = c.timeout
		}
		limit, lookup := pc.ConnConfig.ConnectTimeout, pc.ConnConfig.LookupFunc
		pc.ConnConfig.LookupFunc = func(ctx context.Context, host string) ([]string, error) {
			ctx, cancel := context.WithTimeout(ctx, limit)
			defer cancel()
			return lookup(ctx, host)
		}
		p, err := pgxpool.NewWithConfig(ctx, pc)
		if err != nil {
			c.Close()
			return nil, fmt.Errorf("%s: %w", cl, err)
		}
		c.pools[cl] = p
		pctx, cancel := context.WithTimeout(ctx, c.timeout)
		err = p.Ping(pctx)
		cancel()
		if err != nil {
			c.Close()
			return nil, fmt.Errorf("%s: %w", cl, err)
		}
	}
	return c, nil
}

// within bounds one call: the call timeout and, for a call that waits for
// locks, each of those waits.
func (c *Clusters) within(ctx context.Context, lockWaits int) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, c.timeout+time.Duration(lockWaits)*c.lock)
}

// Close releases the connections.
func (c *Clusters) Close() {
	// After a call has timed out the driver tells the cluster to cancel it, and
	// closing a pool waits for that, up to 15 seconds for a cluster that stays
	// silent. The caller is on its way out, so it waits no longer than one call
	// may take; the connections are closed in the background.
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for _, p := range c.pools {
			wg.Add(1)
			go func() { defer wg.Done(); p.Close() }()
		}
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(c.timeout):
	}
}

// Confirmed implements release.Positions: how far the other cluster has
// confirmed owner's WAL.
func (c *Clusters) Confirmed(ctx context.Context, owner pin.Cluster) (pin.LSN, error) {
	ctx, cancel := c.within(ctx, 0)
	defer cancel()
	var s *string
	slot := c.slots[owner]
	err := c.pools[owner].QueryRow(ctx,
		"SELECT confirmed_flush_lsn::text FROM pg_replication_slots WHERE slot_name = $1", slot).Scan(&s)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, fmt.Errorf("no replication slot %q on %s", slot, owner)
	case err != nil:
		return 0, err
	case s == nil:
		return 0, fmt.Errorf("slot %q on %s has no confirmed position yet", slot, owner)
	}
	return pin.ParseLSN(*s)
}

// Slot reports on owner's replication slot: the WAL it holds back, whether the
// other cluster is connected to it, and whether the server has given up on it
// (max_slot_wal_keep_size and the like). A lost slot holds nothing back.
func (c *Clusters) Slot(ctx context.Context, owner pin.Cluster) (obs.Slot, error) {
	ctx, cancel := c.within(ctx, 0)
	defer cancel()
	var b *int64
	var status *string
	var out obs.Slot
	slot := c.slots[owner]
	err := c.pools[owner].QueryRow(ctx,
		"SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn)::bigint, active, wal_status"+
			" FROM pg_replication_slots WHERE slot_name = $1", slot).Scan(&b, &out.Active, &status)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return obs.Slot{}, fmt.Errorf("no replication slot %q on %s", slot, owner)
	case err != nil:
		return obs.Slot{}, err
	}
	out.Lost = status != nil && *status == "lost"
	if b != nil && !out.Lost {
		out.Retained = uint64(max(*b, 0))
	}
	return out, nil
}

// Fence implements reap.Fencer. It fails after the lock timeout if one of the
// holder's guarded transactions, or a connection it holds through walpin.enter,
// is still running.
func (c *Clusters) Fence(ctx context.Context, cluster pin.Cluster, holder pin.HolderID) (pin.LSN, error) {
	ctx, cancel := c.within(ctx, 3)
	defer cancel()
	p := c.pools[cluster]
	tx, err := p.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT set_config('lock_timeout', $1, true)", fmt.Sprintf("%dms", c.lock.Milliseconds())); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, "SELECT walpin.fence($1)", string(holder)); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	// The fence is committed, so no new connection can enter. Wait for those
	// already checked out through the proxy.
	idle, err := p.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer idle.Rollback(ctx)
	if _, err := idle.Exec(ctx, "SELECT set_config('lock_timeout', $1, true)", fmt.Sprintf("%dms", c.lock.Milliseconds())); err != nil {
		return 0, err
	}
	if _, err := idle.Exec(ctx, "SELECT walpin.await_idle($1)", string(holder)); err != nil {
		return 0, err
	}
	if err := idle.Commit(ctx); err != nil {
		return 0, err
	}
	// A client can release the lock above while its statements are still running
	// or queued. A dead proxy's backends exit once they have run them, so wait
	// for that.
	if err := c.awaitExit(ctx, p, holder); err != nil {
		return 0, err
	}
	// After all of these, so the position covers everything the holder wrote.
	var s string
	if err := p.QueryRow(ctx, "SELECT pg_current_wal_lsn()::text").Scan(&s); err != nil {
		return 0, err
	}
	return pin.ParseLSN(s)
}

// awaitExit returns once every backend the holder recorded through walpin.enter
// has exited. A role that may not see a backend's start time waits for whichever
// backend has that process ID.
func (c *Clusters) awaitExit(ctx context.Context, p *pgxpool.Pool, holder pin.HolderID) error {
	deadline := time.Now().Add(c.lock)
	for {
		var alive int
		err := p.QueryRow(ctx, `SELECT count(*) FROM walpin.backends b
			JOIN pg_stat_activity a ON a.pid = b.pid
			WHERE b.holder = $1 AND coalesce(a.backend_start = b.started, true)`, string(holder)).Scan(&alive)
		if err != nil || alive == 0 {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%d backends of the proxy are still running", alive)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Prune removes, on both clusters, the records of backends that have exited. The
// reaper waits only for backends that still exist, so these say nothing. A
// record whose backend cannot be told apart from a newer one with the same
// process ID is kept. It returns how many rows it removed.
func (c *Clusters) Prune(ctx context.Context) (int, error) {
	var n int
	var errs []error
	for _, cl := range []pin.Cluster{pin.Blue, pin.Green} {
		ctx, cancel := c.within(ctx, 0)
		defer cancel()
		tag, err := c.pools[cl].Exec(ctx, `DELETE FROM walpin.backends b WHERE NOT EXISTS (
			SELECT 1 FROM pg_stat_activity a WHERE a.pid = b.pid AND coalesce(a.backend_start = b.started, true))`)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", cl, err))
			continue
		}
		n += int(tag.RowsAffected())
	}
	return n, errors.Join(errs...)
}

// Register records a holder on both clusters so that its guard calls succeed.
// It never lifts an existing fence.
func (c *Clusters) Register(ctx context.Context, holder pin.HolderID) error {
	for cl, p := range c.pools {
		ctx, cancel := c.within(ctx, 0)
		defer cancel()
		if _, err := p.Exec(ctx, "SELECT walpin.register($1)", string(holder)); err != nil {
			return fmt.Errorf("register on %s: %w", cl, err)
		}
	}
	return nil
}

// CurrentLSN returns the cluster's current WAL position. A position read after
// a transaction ends is at or beyond that transaction's commit.
func (c *Clusters) CurrentLSN(ctx context.Context, cluster pin.Cluster) (pin.LSN, error) {
	ctx, cancel := c.within(ctx, 0)
	defer cancel()
	var s string
	if err := c.pools[cluster].QueryRow(ctx, "SELECT pg_current_wal_lsn()::text").Scan(&s); err != nil {
		return 0, err
	}
	return pin.ParseLSN(s)
}
