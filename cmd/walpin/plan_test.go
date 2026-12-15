package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/pin/sqlite"
)

func TestPlanCmdExitCodes(t *testing.T) {
	dir := t.TempDir()
	rampFile := filepath.Join(dir, "ramp")
	os.WriteFile(rampFile, []byte("0\nvip = blue\n"), 0o600)
	badRamp := filepath.Join(dir, "bad")
	os.WriteFile(badRamp, []byte("lots\n"), 0o600)
	tests := []struct {
		name string
		args []string
		want int
	}{
		{"fine", []string{"-tenants", "a,b,c", "-steps", "50,100"}, 0},
		{"with a ramp file", []string{"-tenants", "a,vip", "-steps", "100", "-ramp-file", rampFile}, 0},
		{"json", []string{"-tenants", "a,b", "-steps", "100", "-json"}, 0},
		{"no tenants", []string{"-steps", "100"}, 2},
		{"steps that do not rise", []string{"-tenants", "a", "-steps", "50,25"}, 2},
		{"steps not numbers", []string{"-tenants", "a", "-steps", "half"}, 2},
		{"bad ramp file", []string{"-tenants", "a", "-ramp-file", badRamp}, 2},
		{"one connection string only", []string{"-tenants", "a", "-blue", "x"}, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("WALPIN_TENANTS", "")
			t.Setenv("WALPIN_TENANTS_FILE", "")
			t.Setenv("WALPIN_BLUE", "")
			t.Setenv("WALPIN_GREEN", "")
			if got := planCmd(tt.args); got != tt.want {
				t.Fatalf("exit %d, want %d", got, tt.want)
			}
		})
	}
}

func TestJoin(t *testing.T) {
	n := []string{"a", "b", "c", "d"}
	for _, tt := range []struct {
		n    int
		want string
	}{{0, ""}, {2, "a, b and 2 more"}, {4, "a, b, c, d"}, {-1, "a, b, c, d"}, {9, "a, b, c, d"}} {
		if got := join(n, tt.n); got != tt.want {
			t.Errorf("join(%d) = %q, want %q", tt.n, got, tt.want)
		}
	}
	if strings.Contains(join(nil, 3), "more") {
		t.Error("empty list printed a count")
	}
}

// capture runs f and returns what it printed to stdout.
func capture(t *testing.T, f func() int) (string, int) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	code := f()
	w.Close()
	os.Stdout = old
	return <-done, code
}

// With a store, tenants that are pinned start from where the pin is.
func TestPlanReadsTheStore(t *testing.T) {
	t.Setenv("WALPIN_TENANTS", "")
	t.Setenv("WALPIN_TENANTS_FILE", "")
	t.Setenv("WALPIN_STORE", "")
	t.Setenv("WALPIN_STORE_DSN", "")
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "pins.db")
	if err := sqlite.Init(ctx, path); err != nil {
		t.Fatal(err)
	}
	s, err := sqlite.Open(ctx, path, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Heartbeat(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
	// "moved" is pinned to green with a write the other cluster has not confirmed;
	// "busy" is pinned to blue with a transaction in flight.
	_, tok, err := s.Begin(ctx, "moved", pin.Green)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(ctx, "moved", tok, 99); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Begin(ctx, "busy", pin.Blue); err != nil {
		t.Fatal(err)
	}
	s.Close()

	out, code := capture(t, func() int {
		return planCmd([]string{"-tenants", "moved,busy,idle", "-steps", "100", "-store", path, "-from", "0", "-json"})
	})
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	var pl struct {
		Pinned struct {
			Total    int
			OnBlue   int      `json:"on_blue"`
			OnGreen  int      `json:"on_green"`
			Waiting  []string `json:"waiting_for_replication"`
			InFlight []string `json:"transactions_in_flight"`
		}
		Steps []struct{ Moves []string }
	}
	if err := json.Unmarshal([]byte(out), &pl); err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	if pl.Pinned.Total != 2 || pl.Pinned.OnGreen != 1 || pl.Pinned.OnBlue != 1 ||
		len(pl.Pinned.Waiting) != 1 || pl.Pinned.Waiting[0] != "moved" ||
		len(pl.Pinned.InFlight) != 1 || pl.Pinned.InFlight[0] != "busy" {
		t.Fatalf("pinned: %+v", pl.Pinned)
	}
	// At 100% the two tenants not already on green move; "moved" is there already.
	for _, n := range pl.Steps[0].Moves {
		if n == "moved" {
			t.Fatalf("a tenant pinned to green moves again: %v", pl.Steps[0].Moves)
		}
	}
	if len(pl.Steps[0].Moves) != 2 {
		t.Fatalf("moves %v, want busy and idle", pl.Steps[0].Moves)
	}
}

func TestPlanBackExitCodes(t *testing.T) {
	t.Setenv("WALPIN_TENANTS", "")
	t.Setenv("WALPIN_TENANTS_FILE", "")
	if got := planCmd([]string{"-tenants", "a,b", "-back"}); got != 0 {
		t.Fatalf("-back with defaults: exit %d", got)
	}
	if got := planCmd([]string{"-tenants", "a,b", "-back", "-steps", "10,50"}); got != 2 {
		t.Fatalf("-back with rising steps: exit %d", got)
	}
}
