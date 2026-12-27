package proxy

import (
	"context"
	"testing"
	"time"
)

// A session's next transaction waits for the connection of its last one, but
// not for longer than it is told to, and not at all when none is on its way.
func TestAwaitReturn(t *testing.T) {
	ctx := context.Background()
	var none *state
	if none.awaitReturn(ctx, time.Second) {
		t.Error("no session state: timed out")
	}
	s := &state{}
	if start := time.Now(); s.awaitReturn(ctx, time.Second) || time.Since(start) > 100*time.Millisecond {
		t.Error("nothing on its way: waited")
	}
	ch := make(chan struct{})
	s.willReturn(ch)
	if !s.awaitReturn(ctx, 20*time.Millisecond) {
		t.Error("connection not back: no timeout")
	}
	go func() { time.Sleep(20 * time.Millisecond); close(ch) }()
	if start := time.Now(); s.awaitReturn(ctx, 5*time.Second) || time.Since(start) > time.Second {
		t.Error("connection came back: timed out or waited on")
	}
	if s.awaitReturn(ctx, 5*time.Second) {
		t.Error("connection already back: timed out")
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	s.willReturn(make(chan struct{}))
	if start := time.Now(); s.awaitReturn(gone, 5*time.Second) || time.Since(start) > time.Second {
		t.Error("client gone: waited on")
	}
}
