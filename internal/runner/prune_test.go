package runner_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/runner"
)

type idle struct{}

func (idle) Confirmed(context.Context, pin.Cluster) (pin.LSN, error)           { return 0, nil }
func (idle) Fence(context.Context, pin.Cluster, pin.HolderID) (pin.LSN, error) { return 0, nil }

type failingPruner struct {
	calls  int
	cancel context.CancelFunc
}

func (p *failingPruner) Prune(context.Context) (int, error) {
	if p.calls++; p.calls == 3 {
		p.cancel()
	}
	return 0, errors.New("permission denied")
}

// A pruner that keeps failing is retried, and reported once.
func TestFailingPrunerIsLoggedOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p := &failingPruner{cancel: cancel}
	var lines []string
	err := runner.Run(ctx, runner.Config{Store: pin.NewMemory(0, nil), Positions: idle{}, Fencer: idle{},
		Pruner: p, PruneEvery: time.Millisecond, Interval: 5 * time.Millisecond,
		Logf: func(f string, a ...any) { lines = append(lines, fmt.Sprintf(f, a...)) }})
	if err != nil || p.calls != 3 {
		t.Fatalf("err %v, %d calls", err, p.calls)
	}
	if got := strings.Join(lines, "\n"); got != "error: prune: permission denied" {
		t.Fatalf("log:\n%s", got)
	}
}
