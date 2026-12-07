// Package reap clears the in-flight records left by dead proxies.
//
// A proxy that stops renewing its lease may still have a transaction running on
// a cluster, or may only be slow. So before its records are cleared it is
// condemned in the pin store, which then refuses it, and fenced on both
// clusters, which waits for its running transactions and refuses later ones.
package reap

import (
	"context"
	"errors"
	"fmt"

	"github.com/apjapj/walpin/internal/pin"
)

// Fencer fences a holder on one cluster, using walpin.fence from
// deploy/sql/guard.sql.
type Fencer interface {
	// Fence commits the fence and then returns the cluster's current WAL
	// position. It must fail, rather than wait indefinitely, while one of the
	// holder's transactions is still running.
	Fence(ctx context.Context, cluster pin.Cluster, holder pin.HolderID) (pin.LSN, error)
}

// Once condemns holders whose lease has expired and reaps those it can fence on
// both clusters. It returns the number of in-flight records cleared. A holder
// that cannot be fenced keeps its records and is tried again next time.
func Once(ctx context.Context, s pin.Store, f Fencer) (int, error) {
	holders, err := s.Condemn(ctx)
	if err != nil {
		return 0, fmt.Errorf("condemn: %w", err)
	}
	cleared := 0
	var errs []error
next:
	for _, h := range holders {
		at := map[pin.Cluster]pin.LSN{}
		for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
			lsn, err := f.Fence(ctx, c, h)
			if err != nil {
				errs = append(errs, fmt.Errorf("fence %s on %s: %w", h, c, err))
				continue next
			}
			at[c] = lsn
		}
		n, err := s.Reap(ctx, h, at)
		if err != nil {
			errs = append(errs, fmt.Errorf("reap %s: %w", h, err))
		}
		cleared += n
	}
	return cleared, errors.Join(errs...)
}
