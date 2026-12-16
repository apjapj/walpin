package runner

import (
	"context"
	"errors"
	"testing"

	"github.com/apjapj/walpin/internal/pin"
)

type epochMemory struct{ *pin.Memory }

func (epochMemory) Epoch(context.Context) (pin.Epoch, error) {
	return pin.Epoch{System: "1", Timeline: 2}, nil
}
func (s epochMemory) BeginEpoch(ctx context.Context, tenant string, c pin.Cluster) (pin.Cluster, pin.Token, pin.Epoch, error) {
	owner, tok, err := s.Begin(ctx, tenant, c)
	return owner, tok, pin.Epoch{}, err
}

type failingRecorder struct{ settled bool }

func (failingRecorder) RecordStore(context.Context, pin.Epoch) error {
	return errors.New("cannot record")
}
func (f failingRecorder) Settled(context.Context, pin.Epoch) bool { return f.settled }

type confirmedAll struct{}

func (confirmedAll) Confirmed(context.Context, pin.Cluster) (pin.LSN, error) { return 100, nil }

type noFencer struct{}

func (noFencer) Fence(context.Context, pin.Cluster, pin.HolderID) (pin.LSN, error) { return 0, nil }

// Pins are not released on a timeline no cluster has let run. One already let
// run releases although recording fails, as with one cluster down.
func TestPinsHeldUntilTheTimelineRuns(t *testing.T) {
	for _, settled := range []bool{false, true} {
		s := epochMemory{pin.NewMemory(0, nil)}
		_, tok, err := s.Begin(context.Background(), "a", pin.Blue)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Complete(context.Background(), "a", tok, 10); err != nil {
			t.Fatal(err)
		}
		r := Pass(context.Background(), Config{Store: s, Positions: confirmedAll{}, Fencer: noFencer{}, Recorder: failingRecorder{settled}})
		want := 0
		if settled {
			want = 1
		}
		if r.Released != want || r.Held == settled || r.Err == nil {
			t.Fatalf("settled=%v: %+v", settled, r)
		}
	}
}
