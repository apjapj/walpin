package proxy

import (
	"strings"
	"testing"
)

func TestLeftBehind(t *testing.T) {
	if len(sessionKinds) != len(stats{}.sessionState) {
		t.Fatalf("%d kinds, %d counters", len(sessionKinds), len(stats{}.sessionState))
	}
	var logged []string
	i := &Inventory{cfg: Config{Logf: func(f string, a ...any) { logged = append(logged, f) }}, leftLog: onceLog{limit: 10}}
	i.leftBehind("acme", "10100")
	i.leftBehind("acme", "10000")
	i.leftBehind("acme", "00000")
	i.leftBehind("acme", "")  // the query answered nothing
	i.leftBehind("acme", "1") // nor a row of another shape
	i.leftBehind("globex", "10000")
	got := []uint64{}
	for k := range i.stats.sessionState {
		got = append(got, i.stats.sessionState[k].Load())
	}
	if want := []uint64{3, 0, 1, 0, 0}; len(got) != 5 || got[0] != want[0] || got[1] != 0 || got[2] != 1 || got[3] != 0 || got[4] != 0 {
		t.Fatalf("counted %v, want %v", got, want)
	}
	// Once for each tenant and kind: acme twice, globex once.
	if len(logged) != 3 {
		t.Fatalf("logged %d times: %v", len(logged), logged)
	}
	if !strings.HasPrefix(sessionLeft, "SELECT CASE WHEN EXISTS") || strings.Count(sessionLeft, "CASE WHEN") != len(sessionKinds) {
		t.Fatal(sessionLeft)
	}
}
