// Package plan works out, before a migration step, which tenants each step of
// the ramp would move. It reads nothing and changes nothing: it asks the same
// function the proxy asks (ramp.Config.Preferred), so the answer is what the
// proxy will do with the same tenants, migration id and ramp file. If it is
// given the pins that the store holds, tenants already pinned start from where
// their pin is.
package plan

import (
	"fmt"
	"sort"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/ramp"
)

// Options say what to plan.
type Options struct {
	Migration string
	Tenants   []string
	// Steps are the ramp percentages in the order they will be set: rising for
	// a migration to green, falling for going back.
	Steps     []int
	Overrides map[string]pin.Cluster
	// Back plans the way back to blue: Steps must fall.
	Back bool
	// From is the ramp percentage in force now, which places tenants that have no
	// pin. -1 means the start: 0 going forward, 100 going back.
	From int
	// Pins are the pins the store holds now; nil if it was not read.
	Pins []pin.PinInfo
}

// Step is one ramp setting and what it changes.
type Step struct {
	Percent int      `json:"percent"`
	Moves   []string `json:"moves"`    // tenants that change cluster at this step
	OnGreen int      `json:"on_green"` // tenants on green once the step is in force
}

// Pinned summarises the store's pins.
type Pinned struct {
	Total    int      `json:"total"`
	OnBlue   int      `json:"on_blue"`
	OnGreen  int      `json:"on_green"`
	Waiting  []string `json:"waiting_for_replication,omitempty"` // a write the other cluster has not confirmed
	InFlight []string `json:"transactions_in_flight,omitempty"`
	Unknown  []string `json:"not_in_tenant_list,omitempty"`
}

// Plan is the whole ramp.
type Plan struct {
	Migration   string   `json:"migration_id"`
	Back        bool     `json:"back"`
	From        int      `json:"from_percent"`
	Tenants     int      `json:"tenants"`
	Overrides   int      `json:"overrides"`
	StartGreen  []string `json:"fixed_to_green"` // fixed to green by the ramp file
	NeverMove   []string `json:"fixed_to_blue"`  // fixed to blue by the ramp file
	Unknown     []string `json:"unknown_overrides,omitempty"`
	Pinned      *Pinned  `json:"pinned,omitempty"`
	StartGreenN int      `json:"on_green_at_start"`
	Steps       []Step   `json:"steps"`
	FinalBlue   int      `json:"on_blue_at_end"`
	Notes       []string `json:"notes,omitempty"`
}

// Build lays out the steps.
func Build(o Options) (*Plan, error) {
	if len(o.Tenants) == 0 {
		return nil, fmt.Errorf("no tenants")
	}
	if len(o.Steps) == 0 {
		return nil, fmt.Errorf("no steps")
	}
	for i, p := range o.Steps {
		if p < 0 || p > 100 {
			return nil, fmt.Errorf("step %d%% is outside 0 to 100", p)
		}
		if i > 0 && !o.Back && p <= o.Steps[i-1] {
			return nil, fmt.Errorf("steps must rise: %d%% follows %d%%", p, o.Steps[i-1])
		}
		if i > 0 && o.Back && p >= o.Steps[i-1] {
			return nil, fmt.Errorf("going back, steps must fall: %d%% follows %d%%", p, o.Steps[i-1])
		}
	}
	from := o.From
	if from < 0 {
		from = 0
		if o.Back {
			from = 100
		}
	}
	if from > 100 {
		return nil, fmt.Errorf("from %d%% is outside 0 to 100", from)
	}
	names := append([]string(nil), o.Tenants...)
	sort.Strings(names)
	known := map[string]bool{}
	for _, n := range names {
		known[n] = true
	}
	pl := &Plan{Migration: o.Migration, Back: o.Back, From: from, Tenants: len(names), Overrides: len(o.Overrides)}
	for name, cl := range o.Overrides {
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

	// Where each tenant is now: its pin's owner, or where the ramp sends it.
	here := map[string]pin.Cluster{}
	start := ramp.Config{Percent: from, Overrides: o.Overrides}
	for _, n := range names {
		here[n] = start.Preferred(o.Migration, n)
	}
	if o.Pins != nil {
		pd := &Pinned{}
		for _, p := range o.Pins {
			pd.Total++
			if p.Owner == pin.Green {
				pd.OnGreen++
			} else {
				pd.OnBlue++
			}
			if !known[p.Tenant] {
				pd.Unknown = append(pd.Unknown, p.Tenant)
				continue
			}
			here[p.Tenant] = p.Owner
			if p.LSN != 0 {
				pd.Waiting = append(pd.Waiting, p.Tenant)
			}
			if p.InFlight > 0 {
				pd.InFlight = append(pd.InFlight, p.Tenant)
			}
		}
		sort.Strings(pd.Waiting)
		sort.Strings(pd.InFlight)
		sort.Strings(pd.Unknown)
		pl.Pinned = pd
	}
	green := func() (n int) {
		for _, c := range here {
			if c == pin.Green {
				n++
			}
		}
		return
	}
	pl.StartGreenN = green()

	for _, p := range o.Steps {
		cfg := ramp.Config{Percent: p, Overrides: o.Overrides}
		st := Step{Percent: p, Moves: []string{}}
		for _, n := range names {
			if want := cfg.Preferred(o.Migration, n); want != here[n] {
				here[n] = want
				st.Moves = append(st.Moves, n)
			}
		}
		st.OnGreen = green()
		pl.Steps = append(pl.Steps, st)
	}
	pl.FinalBlue = len(names) - green()

	last := pl.Steps[len(pl.Steps)-1]
	if !o.Back {
		if first := pl.Steps[0]; first.Percent >= 25 && len(first.Moves) >= 10 {
			pl.Notes = append(pl.Notes, fmt.Sprintf("the first step moves %d tenants (%d%%) at once: a first step of 1 to 5%% shows a problem on fewer of them", len(first.Moves), first.Percent))
		}
		if last.Percent < 100 {
			pl.Notes = append(pl.Notes, fmt.Sprintf("the last step is %d%%: %d tenants stay on blue", last.Percent, pl.FinalBlue))
		} else if pl.FinalBlue > 0 {
			pl.Notes = append(pl.Notes, fmt.Sprintf("%d tenants stay on blue because the ramp file fixes them there", pl.FinalBlue))
		}
	} else {
		if last.Percent > 0 {
			pl.Notes = append(pl.Notes, fmt.Sprintf("the last step is %d%%: %d tenants stay on green", last.Percent, len(names)-pl.FinalBlue))
		}
		pl.Notes = append(pl.Notes, "going back needs green's changes to reach blue: check replication from green to blue is running and caught up before the first step")
	}
	if len(pl.Unknown) > 0 {
		pl.Notes = append(pl.Notes, fmt.Sprintf("the ramp file fixes %d names that are not in the tenant list", len(pl.Unknown)))
	}
	if pd := pl.Pinned; pd != nil {
		if len(pd.Waiting) > 0 {
			pl.Notes = append(pl.Notes, fmt.Sprintf("%d tenants hold a write the other cluster has not confirmed yet: they move only after it has", len(pd.Waiting)))
		}
		if len(pd.InFlight) > 0 {
			pl.Notes = append(pl.Notes, fmt.Sprintf("%d tenants have transactions in flight now; a busy tenant may need draining (walpin run -drain-after)", len(pd.InFlight)))
		}
		if len(pd.Unknown) > 0 {
			pl.Notes = append(pl.Notes, fmt.Sprintf("the store pins %d names that are not in the tenant list", len(pd.Unknown)))
		}
	}
	if len(names) < 20 {
		pl.Notes = append(pl.Notes, "with so few tenants the percentages are rough: the hash spreads tenants evenly only over many")
	}
	return pl, nil
}
