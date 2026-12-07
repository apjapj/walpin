package runner_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/runner"
)

// releasing drops one pin per call, so three passes release six.
type releasing struct {
	pin.Store
	calls  int
	cancel context.CancelFunc
}

func (s *releasing) Release(context.Context, pin.Cluster, pin.LSN) (int, error) {
	if s.calls++; s.calls == 6 {
		s.cancel()
	}
	return 1, nil
}

// Releases are summed: one line at once, the rest in one line on stopping.
func TestReleasesAreSummed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s := &releasing{Store: pin.NewMemory(0, nil), cancel: cancel}
	var lines []string
	err := runner.Run(ctx, runner.Config{Store: s, Positions: idle{}, Fencer: idle{},
		ReportEvery: time.Hour, Interval: 5 * time.Millisecond,
		Logf: func(f string, a ...any) { lines = append(lines, fmt.Sprintf(f, a...)) }})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(lines, "\n"); got != "released 2 pins\nreleased 4 pins" {
		t.Fatalf("log:\n%s", got)
	}
}
