package postgres

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

func TestBeyond(t *testing.T) {
	for _, c := range []struct {
		skew, within, max time.Duration
		want              bool
	}{
		{3 * time.Second, 10 * time.Millisecond, 2 * time.Second, true},
		{-3 * time.Second, 10 * time.Millisecond, 2 * time.Second, true},
		{time.Second, 10 * time.Millisecond, 2 * time.Second, false},
		// A slow round trip cannot prove the clocks differ.
		{3 * time.Second, 2 * time.Second, 2 * time.Second, false},
		{time.Hour, 0, 0, false}, // check off
	} {
		if got := beyond(c.skew, c.within, c.max); got != c.want {
			t.Errorf("beyond(%v, %v, %v) = %v", c.skew, c.within, c.max, got)
		}
	}
}

func shifted(d time.Duration) Option {
	return func(s *Store) { s.wall = func() time.Time { return time.Now().Add(d) } }
}

// Open refuses a host whose clock is far from the store server's, says which
// way, and opens when the check is off or the caller brings its own clock.
func TestOpenRefusesASkewedClock(t *testing.T) {
	ctx := context.Background()
	dsn := newStore(t)
	for d, word := range map[time.Duration]string{5 * time.Second: "ahead of", -5 * time.Second: "behind"} {
		s, err := Open(ctx, dsn, 0, nil, shifted(d))
		if err == nil {
			s.Close()
			t.Fatalf("opened with a clock %v off", d)
		}
		if !strings.Contains(err.Error(), word) || !strings.Contains(err.Error(), "5") {
			t.Fatalf("clock %v off: %v", d, err)
		}
	}
	for name, opts := range map[string][]Option{
		"check off":    {shifted(5 * time.Second), WithMaxClockSkew(0)},
		"wider limit":  {shifted(5 * time.Second), WithMaxClockSkew(10 * time.Second)},
		"within limit": {shifted(500 * time.Millisecond)},
	} {
		s, err := Open(ctx, dsn, 0, nil, opts...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		s.Close()
	}
	s, err := Open(ctx, dsn, 0, func() time.Time { return time.Unix(1000, 0) }, shifted(time.Hour))
	if err != nil {
		t.Fatalf("own clock: %v", err)
	}
	s.Close()
}

// Every heartbeat measures the difference again and the metric shows it.
func TestHeartbeatMeasuresTheClock(t *testing.T) {
	ctx := context.Background()
	s := mustOpen(t, newStore(t), 0, nil)
	if err := s.Heartbeat(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
	skew, within, ok := s.ClockSkew()
	if !ok || skew > time.Second || skew < -time.Second || within > time.Second {
		t.Fatalf("skew %v within %v measured %v", skew, within, ok)
	}
	s.wall = func() time.Time { return time.Now().Add(-7 * time.Second) }
	if err := s.Heartbeat(ctx, time.Minute); err != nil {
		t.Fatalf("a heartbeat with a skewed clock must still renew the lease: %v", err)
	}
	if skew, _, _ = s.ClockSkew(); skew > -6*time.Second || skew < -8*time.Second {
		t.Fatalf("skew %v, want about -7s", skew)
	}
	var b bytes.Buffer
	s.WriteMetrics(&b)
	if !strings.Contains(b.String(), "walpin_store_clock_skew_seconds -") || !strings.Contains(b.String(), `walpin_store_batches_total{kind="begin"`) {
		t.Fatalf("metrics:\n%s", b.String())
	}
}
