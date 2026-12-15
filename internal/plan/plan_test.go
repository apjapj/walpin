package plan

import (
	"fmt"
	"testing"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/router"
)

func names(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("t%04d", i)
	}
	return out
}

// The plan must agree with the router the proxy uses, tenant by tenant.
func TestPlanMatchesRouter(t *testing.T) {
	ts := names(500)
	pl, err := Build(Options{Migration: "m1", Tenants: ts, Steps: []int{1, 5, 25, 100}, From: -1})
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, st := range pl.Steps {
		total += len(st.Moves)
		if st.OnGreen != total {
			t.Fatalf("step %d%%: on green %d, moves add up to %d", st.Percent, st.OnGreen, total)
		}
		for _, n := range st.Moves {
			if router.Preferred("m1", n, st.Percent) != pin.Green {
				t.Fatalf("%s moves at %d%% but the router keeps it on blue", n, st.Percent)
			}
		}
	}
	if total != 500 || pl.FinalBlue != 0 {
		t.Fatalf("at 100%% every tenant should be on green: %d moved, %d left", total, pl.FinalBlue)
	}
	// Nobody moves twice.
	seen := map[string]bool{}
	for _, st := range pl.Steps {
		for _, n := range st.Moves {
			if seen[n] {
				t.Fatalf("%s moves twice", n)
			}
			seen[n] = true
		}
	}
}

func TestPlanOverrides(t *testing.T) {
	ts := names(100)
	ov := map[string]pin.Cluster{"t0001": pin.Green, "t0002": pin.Blue, "ghost": pin.Green}
	pl, err := Build(Options{Migration: "m1", Tenants: ts, Steps: []int{50, 100}, Overrides: ov, From: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(pl.StartGreen) != 1 || pl.StartGreen[0] != "t0001" {
		t.Fatalf("start on green: %v", pl.StartGreen)
	}
	if len(pl.NeverMove) != 1 || pl.NeverMove[0] != "t0002" || pl.FinalBlue != 1 {
		t.Fatalf("stay on blue: %v, final blue %d", pl.NeverMove, pl.FinalBlue)
	}
	if len(pl.Unknown) != 1 || pl.Unknown[0] != "ghost" {
		t.Fatalf("unknown: %v", pl.Unknown)
	}
	for _, st := range pl.Steps {
		for _, n := range st.Moves {
			if n == "t0001" || n == "t0002" {
				t.Fatalf("%s is fixed by the ramp file but moves at %d%%", n, st.Percent)
			}
		}
	}
}

func TestPlanRefusesBadInput(t *testing.T) {
	ts := names(5)
	for _, steps := range [][]int{nil, {5, 5}, {25, 10}, {-1}, {101}} {
		if _, err := Build(Options{Migration: "m", Tenants: ts, Steps: steps, From: -1}); err == nil {
			t.Errorf("steps %v accepted", steps)
		}
	}
	if _, err := Build(Options{Migration: "m", Steps: []int{100}, From: -1}); err == nil {
		t.Error("no tenants accepted")
	}
}

// Going back mirrors going forward: the tenants that moved at the 100% step of a
// forward plan come back at the 0% step of the reverse one, and nobody moves twice.
func TestPlanBack(t *testing.T) {
	ts := names(300)
	back, err := Build(Options{Migration: "m1", Tenants: ts, Steps: []int{75, 50, 25, 0}, Back: true, From: -1})
	if err != nil {
		t.Fatal(err)
	}
	if back.StartGreenN != 300 || back.FinalBlue != 300 {
		t.Fatalf("on green at start %d, on blue at end %d", back.StartGreenN, back.FinalBlue)
	}
	total := 0
	for _, st := range back.Steps {
		total += len(st.Moves)
		for _, n := range st.Moves {
			if router.Preferred("m1", n, st.Percent) != pin.Blue {
				t.Fatalf("%s comes back at %d%% but the router keeps it on green", n, st.Percent)
			}
		}
	}
	if total != 300 {
		t.Fatalf("%d tenants came back, want 300", total)
	}
	if _, err := Build(Options{Migration: "m", Tenants: ts, Steps: []int{0, 50}, Back: true, From: -1}); err == nil {
		t.Error("rising steps accepted for going back")
	}
}

// A half-finished migration plans from where the pins are.
func TestPlanFromPins(t *testing.T) {
	ts := names(200)
	// Everything is at 25% and nothing is pinned: the 50% step moves only the
	// tenants between 25% and 50%.
	fresh, err := Build(Options{Migration: "m1", Tenants: ts, Steps: []int{50}, From: 25})
	if err != nil {
		t.Fatal(err)
	}
	all, _ := Build(Options{Migration: "m1", Tenants: ts, Steps: []int{25, 50}, From: -1})
	if len(fresh.Steps[0].Moves) != len(all.Steps[1].Moves) {
		t.Fatalf("from 25%%: %d move, want %d", len(fresh.Steps[0].Moves), len(all.Steps[1].Moves))
	}
	// A pin on green for a tenant the ramp would keep on blue means it is already
	// on green: it does not move at the step that sends it there.
	var blueAt50 string
	for _, n := range ts {
		if router.Preferred("m1", n, 50) == pin.Green && router.Preferred("m1", n, 25) == pin.Blue {
			blueAt50 = n
			break
		}
	}
	pinned, err := Build(Options{Migration: "m1", Tenants: ts, Steps: []int{50}, From: 25,
		Pins: []pin.PinInfo{{Tenant: blueAt50, Owner: pin.Green, LSN: 5}, {Tenant: "ghost", Owner: pin.Blue}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(pinned.Steps[0].Moves) != len(fresh.Steps[0].Moves)-1 {
		t.Fatalf("a tenant already pinned to green should not move again: %d vs %d", len(pinned.Steps[0].Moves), len(fresh.Steps[0].Moves))
	}
	if p := pinned.Pinned; p.Total != 2 || len(p.Waiting) != 1 || len(p.Unknown) != 1 {
		t.Fatalf("pinned summary: %+v", p)
	}
}
