package release

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/apjapj/walpin/internal/pin"
)

const leaseGrace = 2 * time.Second

// DrainTimes says where a drain's time went.
type DrainTimes struct {
	// Start is how long it took to begin holding the tenant's new transactions:
	// the wait for the transaction starts that were under way.
	Start time.Duration
	// Transactions is how long the transactions in flight then took to end. It
	// is zero, and Replication holds all of the wait, with a store that cannot
	// count one tenant's transactions.
	Transactions time.Duration
	// Replication is how long the other cluster then took to confirm the
	// tenant's last write, and the pin to be dropped.
	Replication time.Duration
}

// Total is the whole drain: how long the tenant's new transactions were held.
func (t DrainTimes) Total() time.Duration { return t.Start + t.Transactions + t.Replication }

// Drain moves a busy tenant off its pin: it holds the tenant's new transactions,
// waits for those in flight to complete and for replication to catch up, then
// drops the pin. Held transactions then proceed with their preferred cluster.
//
// If that takes longer than timeout, or ctx is done, the drain is cancelled and
// the tenant stays where it was. A tenant without a pin needs no drain.
func Drain(ctx context.Context, s pin.Store, tenant string, p Positions, timeout, poll time.Duration) error {
	_, err := DrainTimed(ctx, s, tenant, p, timeout, poll)
	return err
}

// DrainTimed is Drain, also saying where the time went. The times are filled
// in as far as the drain got, also when it fails.
func DrainTimed(ctx context.Context, s pin.Store, tenant string, p Positions, timeout, poll time.Duration) (times DrainTimes, err error) {
	if timeout <= 0 || poll <= 0 {
		return times, errors.New("drain needs a positive timeout and poll interval")
	}
	began := time.Now()
	// The lease outlives the timeout, so it only matters if this process dies.
	id, owner, pinned, err := s.StartDrain(ctx, tenant, timeout+leaseGrace)
	times.Start = time.Since(began)
	if err != nil || !pinned {
		return times, err
	}
	held := time.Now()
	// idle is when nothing was in flight any more; zero until that is known.
	var idle time.Time
	busy, _ := s.(pin.Busy)
	finished := false
	defer func() {
		now := time.Now()
		if idle.IsZero() {
			if busy != nil {
				times.Transactions = now.Sub(held)
			} else {
				times.Replication = now.Sub(held)
			}
		} else {
			times.Transactions, times.Replication = idle.Sub(held), now.Sub(idle)
		}
		if finished {
			return
		}
		// Cancel even if ctx is done.
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), leaseGrace)
		defer cancel()
		if e := s.CancelDrain(c, tenant, id); e != nil {
			err = errors.Join(err, fmt.Errorf("cancel drain; the lease will expire: %w", e))
		}
	}()

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tick := time.NewTicker(poll)
	defer tick.Stop()
	var readErr error
	for {
		if ctx.Err() == nil {
			lsn, e := p.Confirmed(ctx, owner)
			if e == nil {
				finished, e = s.FinishDrain(ctx, tenant, id, lsn)
				if finished {
					return times, nil
				}
			}
			readErr = e
			// New transactions are held, so once nothing is in flight it stays
			// so: the count is asked only until then.
			if busy != nil && idle.IsZero() && ctx.Err() == nil {
				if n, e := busy.InFlight(ctx, tenant); e == nil && n == 0 {
					idle = time.Now()
				}
			}
		}
		select {
		case <-ctx.Done():
			return times, fmt.Errorf("drain of %q on %s cancelled: %w", tenant, owner, errors.Join(ctx.Err(), readErr))
		case <-tick.C:
		}
	}
}
