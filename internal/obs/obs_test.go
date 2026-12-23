package obs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
)

type fakeStore struct{ snap pin.Snapshot }

func (f fakeStore) Snapshot(context.Context) (pin.Snapshot, error) { return f.snap, nil }

type fakePos map[pin.Cluster]pin.LSN

func (f fakePos) Confirmed(_ context.Context, c pin.Cluster) (pin.LSN, error) { return f[c], nil }

func TestMetrics(t *testing.T) {
	now := time.Unix(1000, 0)
	snap := pin.Snapshot{
		Pins: []pin.PinInfo{
			{Tenant: "a", Owner: pin.Blue, LSN: 150, LastWrite: now.Add(-30 * time.Second), InFlight: 1},
			{Tenant: "b", Owner: pin.Blue, LSN: 100, LastWrite: now.Add(-90 * time.Second)},
			{Tenant: "c", Owner: pin.Green},
		},
		Holders: []pin.HolderInfo{
			{ID: "live", Until: now.Add(5 * time.Second)},
			{ID: "old", Until: now.Add(-5 * time.Second)},
			{ID: "dead", Until: now.Add(-50 * time.Second), Condemned: true},
			{ID: "gone", Until: now.Add(-60 * time.Second), Condemned: true, Reaped: true},
		},
	}
	var buf bytes.Buffer
	err := Source{Store: fakeStore{snap}, Positions: fakePos{pin.Blue: 120, pin.Green: 0}, Now: func() time.Time { return now },
		Extra: func(w io.Writer) { w.Write([]byte("extra_line 1\n")) }}.WriteMetrics(context.Background(), &buf)
	if err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	for _, want := range []string{
		`walpin_pins{owner="blue"} 2`,
		`walpin_pins{owner="green"} 1`,
		`walpin_pins_with_writes 2`,
		`walpin_transactions_in_flight{owner="blue"} 1`,
		`walpin_oldest_pin_write_age_seconds{owner="blue"} 90.000`,
		`walpin_release_wait_bytes{owner="blue"} 30`,
		`walpin_release_wait_bytes{owner="green"} 0`,
		`walpin_slot_readable{owner="blue"} 1`,
		`walpin_holders{state="live"} 1`,
		`walpin_holders{state="expired"} 1`,
		`walpin_holders{state="condemned"} 1`,
		`walpin_oldest_transaction_age_seconds{state="live"} 0.000`,
		`extra_line 1`,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, name := range []string{`"a"`, `"b"`, `"c"`, "tenant"} {
		if strings.Contains(strings.ReplaceAll(got, "# HELP", ""), name) && name != "tenant" {
			t.Errorf("metrics name a tenant: %s", name)
		}
	}
}

func TestHealthAndReadiness(t *testing.T) {
	var why error
	h := Source{Ready: func() error { return why }}.Handler()
	status := func(path string) int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w.Code
	}
	if status("/healthz") != 200 || status("/readyz") != 200 {
		t.Fatal("not ready at start")
	}
	why = errors.New("shutting down")
	if status("/healthz") != 200 || status("/readyz") != 503 {
		t.Fatal("want healthy and not ready")
	}
	never := httptest.NewRecorder()
	Source{}.Handler().ServeHTTP(never, httptest.NewRequest("GET", "/readyz", nil))
	if never.Code != 200 {
		t.Fatalf("without Ready: %d", never.Code)
	}
}

// With a token, /metrics answers only a reader that sends it; health and
// readiness stay open for probes.
func TestMetricsToken(t *testing.T) {
	const token = "0123456789abcdefTOKEN"
	h := Source{Token: token, Store: fakeStore{}}.Handler()
	get := func(path, auth string) int {
		r := httptest.NewRequest("GET", path, nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for auth, want := range map[string]int{"": 401, "Bearer wrong-token-000000000": 401, "Bearer " + token + "x": 401,
		"Basic " + token: 401, token: 401, "Bearer " + token: 200} {
		if got := get("/metrics", auth); got != want {
			t.Errorf("/metrics with Authorization %q: %d, want %d", auth, got, want)
		}
	}
	if get("/healthz", "") != 200 || get("/readyz", "") != 200 {
		t.Error("health and readiness must not need the token")
	}
	dir := t.TempDir()
	for content, ok := range map[string]bool{token + "\n": true, "short\n": false, "two words that are long enough\n": false, "": false} {
		p := filepath.Join(dir, "t")
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := ReadToken(p)
		if (err == nil) != ok || (ok && got != token) {
			t.Errorf("token file %q: %q, %v", content, got, err)
		}
	}
}
