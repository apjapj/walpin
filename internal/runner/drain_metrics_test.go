package runner

import (
	"strings"
	"testing"
	"time"
)

func TestDrainStatsMetrics(t *testing.T) {
	s := NewDrainStats()
	s.Started.Add(2)
	s.Done.Add(1)
	s.Held.Add(3 * time.Second)
	s.Start.Add(20 * time.Millisecond)
	s.Transactions.Add(200 * time.Millisecond)
	s.Replication.Add(2780 * time.Millisecond)
	var b strings.Builder
	s.WriteMetrics(&b)
	for _, want := range []string{
		`walpin_runner_drains_total{outcome="started"} 2`,
		`walpin_runner_drains_total{outcome="done"} 1`,
		`walpin_runner_drains_total{outcome="failed"} 0`,
		"# TYPE walpin_runner_drain_seconds histogram",
		`walpin_runner_drain_seconds_bucket{le="2.5"} 0`,
		`walpin_runner_drain_seconds_bucket{le="5"} 1`,
		`walpin_runner_drain_seconds_bucket{le="30"} 1`,
		"walpin_runner_drain_seconds_count 1",
		`walpin_runner_drain_phase_seconds_bucket{phase="start",le="0.1"} 1`,
		`walpin_runner_drain_phase_seconds_bucket{phase="transactions",le="0.1"} 0`,
		`walpin_runner_drain_phase_seconds_bucket{phase="transactions",le="0.25"} 1`,
		`walpin_runner_drain_phase_seconds_bucket{phase="replication",le="5"} 1`,
		`walpin_runner_drain_phase_seconds_count{phase="replication"} 1`,
	} {
		if !strings.Contains(b.String(), want+"\n") {
			t.Errorf("missing %q in:\n%s", want, b.String())
		}
	}
	if n := strings.Count(b.String(), "# TYPE walpin_runner_drain_phase_seconds "); n != 1 {
		t.Errorf("the phase histogram has %d TYPE lines, want 1", n)
	}
}
