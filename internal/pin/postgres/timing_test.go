package postgres

import (
	"strings"
	"testing"
	"time"
)

func TestSlowCalls(t *testing.T) {
	var c slowCalls
	t0 := time.Now()
	if got := c.add(t0, time.Second, time.Second); !strings.Contains(got, "1 calls") {
		t.Fatalf("first slow call: %q", got)
	}
	if got := c.add(t0.Add(time.Second), 3*time.Second, time.Second); got != "" {
		t.Fatalf("reported again too soon: %q", got)
	}
	got := c.add(t0.Add(slowReport), time.Second, 0)
	if !strings.Contains(got, "2 calls") || !strings.Contains(got, "waited 3s") {
		t.Fatalf("summary: %q", got)
	}
}
