package proxy

import (
	"context"
	"strings"
	"testing"
)

func TestLoginGate(t *testing.T) {
	var lines []string
	sessions := 0
	g := &loginGate{limit: 1, sessions: func() int { return sessions }, logf: func(f string, a ...any) { lines = append(lines, f) }}
	ctx := context.Background()
	ran := 0
	err := g.Run(ctx, func() {
		// one login in progress: a second is refused, and its work is not run
		if err := g.Run(ctx, func() { ran++ }); err != errTooManyLogins {
			t.Errorf("second login: got %v", err)
		}
		// the first has become a session: it no longer counts as logging in
		sessions = 1
		if err := g.Run(ctx, func() { ran++ }); err != nil {
			t.Errorf("login beside a session: got %v", err)
		}
		sessions = 0
		g.Run(ctx, func() {}) // refused again: no second log line within ten seconds
	})
	if err != nil || ran != 1 {
		t.Fatalf("err %v, ran %d", err, ran)
	}
	if g.refused.Load() != 2 || g.inside.Load() != 0 {
		t.Fatalf("refused %d, inside %d", g.refused.Load(), g.inside.Load())
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "-max-pending-logins") {
		t.Fatalf("log lines: %q", lines)
	}
}
