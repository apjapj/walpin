// Package release drops pins once replication has caught up.
package release

import (
	"context"
	"errors"
	"fmt"

	"github.com/apjapj/walpin/internal/pin"
)

// Positions reports how far the other cluster has confirmed owner's WAL.
type Positions interface {
	Confirmed(ctx context.Context, owner pin.Cluster) (pin.LSN, error)
}

// Once releases every pin that replication allows and returns how many it
// dropped. If one cluster's position cannot be read, its pins are kept and the
// other cluster is still processed.
func Once(ctx context.Context, s pin.Store, p Positions) (int, error) {
	var n int
	var errs []error
	for _, owner := range []pin.Cluster{pin.Blue, pin.Green} {
		lsn, err := p.Confirmed(ctx, owner)
		if err != nil {
			errs = append(errs, fmt.Errorf("position for %s: %w", owner, err))
			continue
		}
		dropped, err := s.Release(ctx, owner, lsn)
		if err != nil {
			errs = append(errs, fmt.Errorf("release for %s: %w", owner, err))
		}
		n += dropped
	}
	return n, errors.Join(errs...)
}
