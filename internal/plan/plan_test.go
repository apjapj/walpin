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
	pl, err := Build("m1", ts, []int{1, 5, 25, 100}, nil)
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
	pl, err := Build("m1", ts, []int{50, 100}, ov)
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
		if _, err := Build("m", ts, steps, nil); err == nil {
			t.Errorf("steps %v accepted", steps)
		}
	}
	if _, err := Build("m", nil, []int{100}, nil); err == nil {
		t.Error("no tenants accepted")
	}
}
