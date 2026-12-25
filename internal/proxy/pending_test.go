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
	g.Run(ctx, func() {
		if g.over() {
			t.Error("one login in progress is within a limit of 1")
		}
		g.Run(ctx, func() {
			if !g.over() {
				t.Error("two logins in progress are over a limit of 1")
			}
			g.refuse()
			g.refuse() // no second log line within ten seconds
			// the first has become a session: it no longer counts as logging in
			sessions = 1
			if g.over() {
				t.Error("a session counted as a login in progress")
			}
		})
	})
	if g.refused.Load() != 2 || g.inside.Load() != 0 {
		t.Fatalf("refused %d, inside %d", g.refused.Load(), g.inside.Load())
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "-max-pending-logins") {
		t.Fatalf("log lines: %q", lines)
	}
}

func TestWriteWindow(t *testing.T) {
	i := &Inventory{}
	i.sawWrite("a")
	if i.wroteLately("a") {
		t.Fatal("no window: always ask")
	}
	i.cfg.WriteWindow = 1e9
	if i.wroteLately("a") {
		t.Fatal("nothing seen yet")
	}
	i.sawWrite("a")
	if !i.wroteLately("a") || i.wroteLately("b") {
		t.Fatal("a wrote just now, b did not")
	}
	i.cfg.WriteWindow = 1
	if i.wroteLately("a") {
		t.Fatal("the window is over")
	}
}
