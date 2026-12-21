package runner

import (
	"context"
	"fmt"
	"time"
)

// AutoPause pauses the ramp when the migration looks unwell, so that the runner
// stops draining tenants and nobody raises the ramp before someone has looked.
// It never resumes: that is an operator's decision.
type AutoPause struct {
	// AfterErrors pauses when this many passes in a row failed. Zero: never.
	AfterErrors int
	// LagBytes pauses when replication in either direction is further behind
	// than this for at least For. Zero: never.
	LagBytes int64
	For      time.Duration
	// Lag returns the larger of the two directions' lag in bytes.
	Lag func(context.Context) (int64, error)
	// Pause pauses the ramp and says whether this call did it.
	Pause func(ctx context.Context, reason string) (bool, error)
	Logf  func(string, ...any)
	Now   func() time.Time

	errs     int
	lagSince time.Time
	tripped  bool
}

// Observe takes one pass's result. Wire it to Config.AfterPass.
func (a *AutoPause) Observe(ctx context.Context, r Result) {
	now := time.Now()
	if a.Now != nil {
		now = a.Now()
	}
	reason := ""
	// A stale store is not this migration's failure, and nothing must be
	// written to it.
	if r.Stale {
		return
	}
	if r.Err != nil {
		a.errs++
	} else {
		a.errs = 0
	}
	if a.AfterErrors > 0 && a.errs >= a.AfterErrors {
		reason = fmt.Sprintf("%d runner passes in a row failed; last: %v", a.errs, r.Err)
	}
	if a.LagBytes > 0 && a.Lag != nil {
		// A lag that cannot be read is neither over nor under the limit; the
		// failed passes cover a cluster that is down.
		if lag, err := a.Lag(ctx); err == nil {
			switch {
			case lag <= a.LagBytes:
				a.lagSince = time.Time{}
			case a.lagSince.IsZero():
				a.lagSince = now
			case now.Sub(a.lagSince) >= a.For && reason == "":
				reason = fmt.Sprintf("replication is %d bytes behind, over the limit of %d for %s", lag, a.LagBytes, now.Sub(a.lagSince).Round(time.Second))
			}
		}
	}
	if reason == "" {
		a.tripped = false
		return
	}
	if a.tripped {
		return
	}
	changed, err := a.Pause(ctx, reason)
	if err != nil {
		if a.Logf != nil {
			a.Logf("could not pause the ramp (%s): %v", reason, err)
		}
		return
	}
	a.tripped = true
	if changed && a.Logf != nil {
		a.Logf("ramp paused: %s. No tenant is drained and the ramp cannot be changed until `walpin ramp resume`", reason)
	}
}
