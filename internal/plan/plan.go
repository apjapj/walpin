// Package plan works out, before a migration starts, which tenants each step of
// the ramp would send to green. It reads nothing and changes nothing: it asks
// the same function the proxy asks (ramp.Config.Preferred), so the answer is
// what the proxy will do with the same tenants, migration id and ramp file.
package plan

import (
	"fmt"
	"sort"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/ramp"
)

// Step is one ramp setting and what it changes.
type Step struct {
	Percent int      `json:"percent"`
	Moves   []string `json:"moves"`    // tenants that go to green at this step, by name
	OnGreen int      `json:"on_green"` // tenants on green once the step is in force
}

// Plan is the whole ramp.
type Plan struct {
	Migration  string   `json:"migration_id"`
	Tenants    int      `json:"tenants"`
	Overrides  int      `json:"overrides"`
	StartGreen []string `json:"start_on_green"` // fixed to green by the ramp file: green before the first step
	NeverMove  []string `json:"stay_on_blue"`   // fixed to blue by the ramp file
	Unknown    []string `json:"unknown_overrides,omitempty"`
	Steps      []Step   `json:"steps"`
	FinalBlue  int      `json:"on_blue_at_end"`
	Notes      []string `json:"notes,omitempty"`
}

// Build lays out the steps. percents must rise strictly, each 0 to 100.
// overrides may be nil.
func Build(migrationID string, tenants []string, percents []int, overrides map[string]pin.Cluster) (*Plan, error) {
	if len(tenants) == 0 {
		return nil, fmt.Errorf("no tenants")
	}
	if len(percents) == 0 {
		return nil, fmt.Errorf("no steps")
	}
	for i, p := range percents {
		if p < 0 || p > 100 {
			return nil, fmt.Errorf("step %d%% is outside 0 to 100", p)
		}
		if i > 0 && p <= percents[i-1] {
			return nil, fmt.Errorf("steps must rise: %d%% follows %d%%", p, percents[i-1])
		}
	}
	names := append([]string(nil), tenants...)
	sort.Strings(names)
	known := map[string]bool{}
	for _, n := range names {
		known[n] = true
	}
	pl := &Plan{Migration: migrationID, Tenants: len(names), Overrides: len(overrides)}
	for name, cl := range overrides {
		switch {
		case !known[name]:
			pl.Unknown = append(pl.Unknown, name)
		case cl == pin.Green:
			pl.StartGreen = append(pl.StartGreen, name)
		default:
			pl.NeverMove = append(pl.NeverMove, name)
		}
	}
	sort.Strings(pl.Unknown)
	sort.Strings(pl.StartGreen)
	sort.Strings(pl.NeverMove)

	on := map[string]bool{}
	for _, n := range pl.StartGreen {
		on[n] = true
	}
	for _, p := range percents {
		cfg := ramp.Config{Percent: p, Overrides: overrides}
		st := Step{Percent: p, Moves: []string{}}
		for _, n := range names {
			if cfg.Preferred(migrationID, n) == pin.Green && !on[n] {
				on[n] = true
				st.Moves = append(st.Moves, n)
			}
		}
		st.OnGreen = len(on)
		pl.Steps = append(pl.Steps, st)
	}
	pl.FinalBlue = len(names) - len(on)

	first := pl.Steps[0]
	if first.Percent >= 25 && len(names) >= 10 {
		pl.Notes = append(pl.Notes, fmt.Sprintf("the first step moves %d tenants (%d%%) at once: a first step of 1 to 5%% shows a problem on fewer of them", len(first.Moves), first.Percent))
	}
	if last := pl.Steps[len(pl.Steps)-1]; last.Percent < 100 {
		pl.Notes = append(pl.Notes, fmt.Sprintf("the last step is %d%%: %d tenants stay on blue", last.Percent, pl.FinalBlue))
	} else if pl.FinalBlue > 0 {
		pl.Notes = append(pl.Notes, fmt.Sprintf("%d tenants stay on blue because the ramp file fixes them there", pl.FinalBlue))
	}
	if len(pl.Unknown) > 0 {
		pl.Notes = append(pl.Notes, fmt.Sprintf("the ramp file fixes %d names that are not in the tenant list", len(pl.Unknown)))
	}
	if len(names) < 20 {
		pl.Notes = append(pl.Notes, "with so few tenants the percentages are rough: the hash spreads tenants evenly only over many")
	}
	return pl, nil
}
