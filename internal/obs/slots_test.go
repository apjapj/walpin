package obs

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/apjapj/walpin/internal/pin"
)

type fakeSlots struct{}

func (fakeSlots) Slot(_ context.Context, c pin.Cluster) (Slot, error) {
	if c == pin.Green {
		return Slot{}, errors.New("no slot")
	}
	return Slot{Retained: 4096, Active: true}, nil
}

type lostSlots struct{}

func (lostSlots) Slot(context.Context, pin.Cluster) (Slot, error) { return Slot{Lost: true}, nil }

// A lost slot says so, and has no byte count that would read as no backlog.
func TestWriteLostSlot(t *testing.T) {
	var b strings.Builder
	writeSlots(context.Background(), &b, lostSlots{})
	if got := b.String(); !strings.Contains(got, `walpin_slot_lost{owner="blue"} 1`) || strings.Contains(got, "walpin_slot_retained_bytes{") {
		t.Fatalf("got:\n%s", got)
	}
}

// A slot that cannot be read has no series, rather than a zero.
func TestWriteSlots(t *testing.T) {
	var b strings.Builder
	writeSlots(context.Background(), &b, fakeSlots{})
	got := b.String()
	for _, want := range []string{`walpin_slot_retained_bytes{owner="blue"} 4096`, `walpin_slot_active{owner="blue"} 1`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, `owner="green"`) {
		t.Errorf("a series for the unreadable slot:\n%s", got)
	}
}
