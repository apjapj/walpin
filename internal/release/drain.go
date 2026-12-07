package release

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/apjapj/walpin/internal/pin"
)

const leaseGrace = 2 * time.Second

// Drain moves a busy tenant off its pin: it holds the tenant's new transactions,
// waits for those in flight to complete and for replication to catch up, then
// drops the pin. Held transactions then proceed with their preferred cluster.
//
// If that takes longer than timeout, or ctx is done, the drain is cancelled and
// the tenant stays where it was. A tenant without a pin needs no drain.
func Drain(ctx context.Context, s pin.Store, tenant string, p Positions, timeout, poll time.Duration) (err error) {
	if timeout <= 0 || poll <= 0 {
		return errors.New("drain needs a positive timeout and poll interval")
	}
	// The lease outlives the timeout, so it only matters if this process dies.
	id, owner, pinned, err := s.StartDrain(ctx, tenant, timeout+leaseGrace)
	if err != nil || !pinned {
		return err
	}
	finished := false
	defer func() {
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
					return nil
				}
			}
			readErr = e
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("drain of %q on %s cancelled: %w", tenant, owner, errors.Join(ctx.Err(), readErr))
		case <-tick.C:
		}
	}
}
