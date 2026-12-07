package release

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
)

func begin(t *testing.T, s pin.Store, c pin.Cluster) (pin.Cluster, pin.Token) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	owner, tx, err := s.Begin(ctx, "acme", c)
	if err != nil {
		t.Fatal(err)
	}
	return owner, tx
}

func TestDrainHoldsNewTransactionsThenMoves(t *testing.T) {
	s := pin.NewMemory(time.Hour, nil)
	_, running := begin(t, s, pin.Blue)
	done := make(chan error, 1)
	go func() {
		done <- Drain(context.Background(), s, "acme", positions{pin.Blue: 50}, 5*time.Second, time.Millisecond)
	}()

	// Probe until the drain holds new transactions.
	for {
		short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		_, probe, err := s.Begin(short, "acme", pin.Green)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := s.CompleteRead(context.Background(), "acme", probe); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	if _, _, _, err := s.StartDrain(context.Background(), "acme", time.Second); !errors.Is(err, pin.ErrDraining) {
		t.Fatalf("second drain: %v", err)
	}
	if n, err := s.Release(context.Background(), pin.Blue, 1000); n != 0 || err != nil {
		t.Fatal("Release interfered with a drain")
	}

	var held pin.Cluster
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		held, _ = begin(t, s, pin.Green)
	}()
	if err := s.Complete(context.Background(), "acme", running, 50); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if held != pin.Green {
		t.Fatalf("held transaction ran on %q, want green", held)
	}
}

func TestDrainGivesUpAndLeavesTenant(t *testing.T) {
	for name, p := range map[string]positions{"lagging": {pin.Blue: 49}, "unreadable": {}} {
		s := pin.NewMemory(0, nil)
		_, tx := begin(t, s, pin.Blue)
		if err := s.Complete(context.Background(), "acme", tx, 50); err != nil {
			t.Fatal(err)
		}
		err := Drain(context.Background(), s, "acme", p, 30*time.Millisecond, time.Millisecond)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s: %v", name, err)
		}
		if owner, _ := begin(t, s, pin.Green); owner != pin.Blue {
			t.Fatalf("%s: moved to %s after a failed drain", name, owner)
		}
	}
}

func TestDrainUnpinnedTenant(t *testing.T) {
	if err := Drain(context.Background(), pin.NewMemory(0, nil), "acme", positions{}, time.Second, time.Millisecond); err != nil {
		t.Fatal(err)
	}
}
