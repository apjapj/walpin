package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/ramp"
)

func TestBuildProgress(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	// At 100 % every tenant is wanted on green; "back" is fixed to blue.
	cfg := ramp.Config{Percent: 100, Overrides: map[string]pin.Cluster{"back": pin.Blue}}
	tenants := []string{"moved", "flying", "behind", "ready", "stays", "back", "drain"}
	pins := []pin.PinInfo{
		{Tenant: "flying", Owner: pin.Blue, InFlight: 2},
		{Tenant: "behind", Owner: pin.Blue, LSN: 5000},
		{Tenant: "ready", Owner: pin.Blue, LSN: 900},
		{Tenant: "stays", Owner: pin.Green, LSN: 10},
		{Tenant: "back", Owner: pin.Green, LSN: 700},
		{Tenant: "drain", Owner: pin.Blue, DrainUntil: now.Add(time.Minute)},
		{Tenant: "stranger", Owner: pin.Blue},
	}
	confirmed := map[pin.Cluster]pin.LSN{pin.Blue: 1000, pin.Green: 500}
	p := buildProgress(cfg, "default", tenants, pins, confirmed, now)
	if p.Tenants != 7 || p.OnGreen != 2 || p.OnBlue != 0 || p.Unknown != 1 {
		t.Fatalf("%+v", p)
	}
	if n := p.held(p.ToGreen); n != 4 {
		t.Fatalf("waiting for green: %d, %+v", n, p.ToGreen)
	}
	if len(p.ToBlue) != 1 || p.ToBlue[0].Tenants[0] != "back" || p.ToBlue[0].Behind != 200 {
		t.Fatalf("waiting for blue: %+v", p.ToBlue)
	}
	var b bytes.Buffer
	printProgress(&b, p, 5)
	out := b.String()
	for _, want := range []string{
		"Ramp: 100", "Tenants: 7", "2 on green, 0 on blue", "waiting to move to green: 4",
		"transaction in flight: 1 (flying)", "waiting for the other cluster: 1, furthest 4000 bytes behind (behind)",
		"ready: the runner releases it on its next pass: 1 (ready)", "draining: 1 (drain)",
		"waiting to move to blue: 1", "pins of tenants not in the tenant list: 1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}

	// Nothing held: say so.
	b.Reset()
	printProgress(&b, buildProgress(ramp.Config{Percent: 0}, "default", []string{"a", "b"}, nil, nil, now), 5)
	if !strings.Contains(b.String(), "0 on green, 2 on blue") || !strings.Contains(b.String(), "every tenant is where the ramp wants it") {
		t.Errorf("idle:\n%s", b.String())
	}
}

func TestPrintTop(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	pins := []pin.PinInfo{
		{Tenant: "quiet", Owner: pin.Blue},
		{Tenant: "busy", Owner: pin.Blue, InFlight: 7, LastWrite: now.Add(-2 * time.Second)},
		{Tenant: "late", Owner: pin.Blue, LSN: 9000},
	}
	confirmed := map[pin.Cluster]pin.LSN{pin.Blue: 1000}
	v := view{
		snap: pin.Snapshot{Pins: pins}, confirmed: confirmed,
		prog:   buildProgress(ramp.Config{Percent: 100}, "default", []string{"quiet", "busy", "late"}, pins, confirmed, now),
		health: "a session has held a snapshot for 5m0s",
	}
	var b bytes.Buffer
	printTop(&b, v, 2, now)
	out := b.String()
	busy, late := strings.Index(out, "\nbusy "), strings.Index(out, "\nlate ")
	if busy < 0 || late < busy || strings.Contains(out, "\nquiet ") {
		t.Errorf("order or cut:\n%s", out)
	}
	for _, want := range []string{"Pins: 3, transactions in flight: 7", "and 1 more", "Pin store: a session has held a snapshot", "8000 bytes", "Proxies: 0"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
}
