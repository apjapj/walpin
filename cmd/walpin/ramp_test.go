package main

import (
	"context"
	"errors"
	"testing"

	"github.com/apjapj/walpin/internal/pin/postgres"
	"github.com/apjapj/walpin/internal/pin/sqlite"
	"github.com/apjapj/walpin/internal/ramp"
)

type fakeRamp struct {
	rampStore
	st  postgres.RampState
	ok  bool
	err error
}

func (f *fakeRamp) RampGet(context.Context) (postgres.RampState, bool, error) {
	return f.st, f.ok, f.err
}

func TestFollowedRampLoad(t *testing.T) {
	ctx := context.Background()
	r, _ := ramp.New(0)
	f := &followedRamp{}
	src := &fakeRamp{}
	if _, err := f.load(ctx, src, r); !errors.Is(err, postgres.ErrNoRamp) {
		t.Fatalf("no ramp: %v", err)
	}
	src.ok, src.st = true, postgres.RampState{Version: 1, Config: "30\nacme = green\n"}
	if ch, err := f.load(ctx, src, r); err != nil || !ch || r.Percent() != 30 || r.Preferred("m", "acme") != "green" {
		t.Fatalf("first load: %v %v %d", ch, err, r.Percent())
	}
	if ch, err := f.load(ctx, src, r); err != nil || ch {
		t.Fatalf("same version: %v %v", ch, err)
	}
	// A ramp that cannot be understood changes nothing.
	src.st = postgres.RampState{Version: 2, Config: "lots\n"}
	if _, err := f.load(ctx, src, r); err == nil || r.Percent() != 30 || f.version.Load() != 1 {
		t.Fatalf("bad ramp: %v, still %d%% version %d", err, r.Percent(), f.version.Load())
	}
	// A pause is seen without a change of the ramp itself.
	src.st = postgres.RampState{Version: 3, Config: "30\nacme = green\n", Paused: true}
	if ch, err := f.load(ctx, src, r); err != nil || ch || !f.paused.Load() {
		t.Fatalf("pause: %v %v %v", ch, err, f.paused.Load())
	}
	// A store that cannot be read keeps the ramp and the pause.
	src.err = errors.New("down")
	if _, err := f.load(ctx, src, r); err == nil || r.Percent() != 30 || !f.paused.Load() {
		t.Fatalf("store down: %v", err)
	}
}

func TestSharedRampNeedsThePostgresStore(t *testing.T) {
	if _, err := asRampStore(&sqlite.Store{}); !errors.Is(err, errNoRampStore) {
		t.Fatalf("sqlite: %v", err)
	}
	if _, err := asRampStore(&postgres.Store{}); err != nil {
		t.Fatalf("postgres: %v", err)
	}
}
