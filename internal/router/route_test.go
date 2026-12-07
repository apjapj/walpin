package router

import (
	"context"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
)

func TestRampIsMonotonic(t *testing.T) {
	for _, tenant := range []string{"acme", "globex", "initech", "umbrella"} {
		onGreen := false
		for percent := 0; percent <= 100; percent++ {
			green := Preferred("m1", tenant, percent) == pin.Green
			if onGreen && !green {
				t.Fatalf("%s moved back to blue at %d%%", tenant, percent)
			}
			onGreen = green
		}
		if Preferred("m1", tenant, 0) != pin.Blue || !onGreen {
			t.Fatalf("%s: 0%% must be blue and 100%% green", tenant)
		}
	}
}

func TestPinOverridesRampUntilReplicated(t *testing.T) {
	now := time.Unix(0, 0)
	s := pin.NewMemory(time.Second, func() time.Time { return now })
	begin := func(percent int) (pin.Cluster, pin.Token) {
		owner, tx, err := s.Begin(context.Background(), "acme", Preferred("m1", "acme", percent))
		if err != nil {
			t.Fatal(err)
		}
		return owner, tx
	}

	owner, first := begin(0)
	_, second := begin(0)
	if owner != pin.Blue {
		t.Fatalf("owner = %s, want blue", owner)
	}
	if err := s.Complete(context.Background(), "acme", first, 200); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if n, _ := s.Release(context.Background(), pin.Blue, 1000); n != 0 {
		t.Fatal("released with a transaction in flight")
	}
	// An older position must not lower the pin's high-water mark.
	if err := s.Complete(context.Background(), "acme", second, 100); err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(context.Background(), "acme", second, 100); err != pin.ErrUnknownToken {
		t.Fatalf("double complete: %v", err)
	}
	if n, _ := s.Release(context.Background(), pin.Blue, 1000); n != 0 {
		t.Fatal("released before the minimum hold")
	}
	now = now.Add(time.Second)
	if n, _ := s.Release(context.Background(), pin.Blue, 199); n != 0 {
		t.Fatal("released before replication caught up")
	}
	if n, _ := s.Release(context.Background(), pin.Green, 1000); n != 0 {
		t.Fatal("released by the wrong cluster's position")
	}

	owner, third := begin(100)
	if owner != pin.Blue {
		t.Fatalf("pinned owner = %s, want blue despite 100%% ramp", owner)
	}
	if err := s.Complete(context.Background(), "acme", third, 300); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if n, _ := s.Release(context.Background(), pin.Blue, 300); n != 1 {
		t.Fatalf("released %d pins, want 1", n)
	}
	if owner, _ = begin(100); owner != pin.Green {
		t.Fatalf("owner after release = %s, want green", owner)
	}
}
