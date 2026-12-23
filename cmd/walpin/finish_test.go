package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/obs"
	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/ramp"
)

func TestFinishChecks(t *testing.T) {
	until := time.Unix(1_800_000_000, 0)
	for _, c := range []struct {
		name   string
		cfg    ramp.Config
		to     pin.Cluster
		pins   []pin.PinInfo
		ready  bool
		failed string // a word of the check that must fail
	}{
		{"all on green", ramp.Config{Percent: 100}, pin.Green, nil, true, ""},
		{"pins on green do not block", ramp.Config{Percent: 100}, pin.Green, []pin.PinInfo{{Tenant: "a", Owner: pin.Green, LSN: 9, InFlight: 3}}, true, ""},
		{"ramp not at 100", ramp.Config{Percent: 99}, pin.Green, nil, false, "ramp sends"},
		{"a tenant fixed to blue", ramp.Config{Percent: 100, Overrides: map[string]pin.Cluster{"vip": pin.Blue}}, pin.Green, nil, false, "fixed to blue"},
		{"a tenant fixed to green is fine", ramp.Config{Percent: 100, Overrides: map[string]pin.Cluster{"vip": pin.Green}}, pin.Green, nil, true, ""},
		{"a pin on blue", ramp.Config{Percent: 100}, pin.Green, []pin.PinInfo{{Tenant: "a", Owner: pin.Blue, LSN: 5}}, false, "pin holds"},
		{"in flight on blue", ramp.Config{Percent: 100}, pin.Green, []pin.PinInfo{{Tenant: "a", Owner: pin.Blue, InFlight: 2}}, false, "in flight"},
		{"a drain, even of a green pin", ramp.Config{Percent: 100}, pin.Green, []pin.PinInfo{{Tenant: "a", Owner: pin.Green, DrainUntil: until}}, false, "drain"},
		{"back on blue", ramp.Config{Percent: 0}, pin.Blue, []pin.PinInfo{{Tenant: "a", Owner: pin.Blue}}, true, ""},
		{"back on blue, a pin on green", ramp.Config{Percent: 0}, pin.Blue, []pin.PinInfo{{Tenant: "a", Owner: pin.Green}}, false, "pin holds a tenant on green"},
		{"to blue with the ramp at 100", ramp.Config{Percent: 100}, pin.Blue, nil, false, "ramp sends"},
	} {
		v := finishChecks(c.cfg, false, c.to, c.pins, false, 5)
		if v.Ready != c.ready {
			t.Errorf("%s: ready=%v, want %v: %+v", c.name, v.Ready, c.ready, v.Checks)
		}
		found := c.failed == ""
		for _, k := range v.Checks {
			if !k.OK && strings.Contains(k.Name, c.failed) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: no failed check named %q: %+v", c.name, c.failed, v.Checks)
		}
	}
}

func TestPrintFinish(t *testing.T) {
	var b bytes.Buffer
	v := finishChecks(ramp.Config{Percent: 100}, true, pin.Green, []pin.PinInfo{{Tenant: "t1", Owner: pin.Blue, InFlight: 1}}, true, 5)
	printFinish(&b, v)
	out := b.String()
	for _, want := range []string{"NOT YET  no pin holds a tenant on blue: 1: t1", "paused", "every proxy must have loaded the same file", "Not yet: keep applications on the proxies"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	b.Reset()
	printFinish(&b, finishChecks(ramp.Config{Percent: 100}, false, pin.Green, nil, false, 5))
	if out := b.String(); !strings.Contains(out, "Every tenant is on green") || strings.Contains(out, "NOT YET") {
		t.Errorf("ready output:\n%s", out)
	}
}

func TestProxyChecks(t *testing.T) {
	cfg := ramp.Config{Percent: 100}
	for _, c := range []struct {
		name   string
		live   int
		reads  []proxyRead
		ready  bool
		detail string
	}{
		{"both at 100", 2, []proxyRead{{Addr: "a", Percent: 100}, {Addr: "b", Percent: 100, Clients: 3}}, true, "do not stop the proxies yet"},
		{"idle", 2, []proxyRead{{Addr: "a", Percent: 100}, {Addr: "b", Percent: 100}}, true, "no application uses them"},
		{"one missed the change", 2, []proxyRead{{Addr: "a", Percent: 100}, {Addr: "b", Percent: 0}}, false, "b runs the ramp at 0%"},
		{"one unreachable", 2, []proxyRead{{Addr: "a", Percent: 100}, {Addr: "b", Err: "refused", Percent: -1, Clients: -1}}, false, "b could not be read"},
		{"one not named", 2, []proxyRead{{Addr: "a", Percent: 100}}, false, "1 named with -proxies, 2 alive"},
		{"a tenant fixed on one proxy only", 1, []proxyRead{{Addr: "a", Percent: 100, Overrides: 1}}, false, "has 1 tenants fixed"},
	} {
		v := finishChecks(cfg, false, pin.Green, nil, false, 5)
		proxyChecks(&v, cfg, c.live, c.reads)
		var b bytes.Buffer
		printFinish(&b, v)
		if v.Ready != c.ready || !strings.Contains(b.String(), c.detail) {
			t.Errorf("%s: ready=%v want %v; %q not in:\n%s", c.name, v.Ready, c.ready, c.detail, b.String())
		}
	}
}

func TestParseProxyMetrics(t *testing.T) {
	r := proxyRead{Percent: -1, Overrides: -1, Clients: -1}
	parseProxyMetrics(strings.NewReader("# HELP x y\nwalpin_ramp_percent 40\nwalpin_ramp_overrides 2\nwalpin_proxy_client_connections 7\nother 1\n"), &r)
	if r.Percent != 40 || r.Overrides != 2 || r.Clients != 7 || r.Err != "" {
		t.Errorf("got %+v", r)
	}
	r = proxyRead{Percent: -1}
	parseProxyMetrics(strings.NewReader("go_goroutines 5\n"), &r)
	if r.Err == "" {
		t.Error("a page without the ramp must be an error")
	}
}

func TestWaitFinish(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	now := func() time.Time { return clock }
	sleep := func(d time.Duration) { clock = clock.Add(d) }
	notYet := finishVerdict{Checks: []finishCheck{{Name: "no pin holds a tenant on blue"}}}
	yes := finishVerdict{Ready: true}

	asked := 0
	var progress bytes.Buffer
	v, err := waitFinish(func() (finishVerdict, error) {
		asked++
		if asked < 4 {
			return notYet, nil
		}
		return yes, nil
	}, 30*time.Second, time.Second, now, sleep, &progress)
	if err != nil || !v.Ready || asked != 4 {
		t.Errorf("ready=%v asked=%d err=%v", v.Ready, asked, err)
	}
	if strings.Count(progress.String(), "not yet") != 1 || !strings.Contains(progress.String(), "no pin holds") {
		t.Errorf("progress should name what is in the way once:\n%s", progress.String())
	}

	asked = 0
	v, _ = waitFinish(func() (finishVerdict, error) { asked++; return notYet, nil }, 5*time.Second, time.Second, now, sleep, &progress)
	if v.Ready || asked != 5 {
		t.Errorf("after the time is up: ready=%v asked=%d, want not ready after 5", v.Ready, asked)
	}

	asked = 0
	waitFinish(func() (finishVerdict, error) { asked++; return notYet, nil }, 0, time.Second, now, sleep, &progress)
	if asked != 1 {
		t.Errorf("without -wait it asks once, asked %d", asked)
	}

	asked = 0
	_, err = waitFinish(func() (finishVerdict, error) { asked++; return finishVerdict{}, errors.New("store down") }, time.Minute, time.Second, now, sleep, &progress)
	if err == nil || asked != 1 {
		t.Errorf("a failed read must end the wait: err=%v asked=%d", err, asked)
	}
}

// finish reads a proxy that wants a token only with the token, and says what is
// missing without it. A draining proxy is shown as such.
func TestReadProxyWithToken(t *testing.T) {
	const token = "0123456789abcdefTOKEN"
	src := obs.Source{Token: token, Store: emptyStore{}, Extra: func(w io.Writer) {
		io.WriteString(w, "walpin_ramp_percent 100\nwalpin_ramp_overrides 0\nwalpin_proxy_client_connections 3\nwalpin_proxy_draining 1\n")
	}}
	srv := httptest.NewServer(src.Handler())
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	if r := readProxy(context.Background(), addr, ""); !strings.Contains(r.Err, "-proxies-token-file") {
		t.Errorf("without the token: %+v", r)
	}
	r := readProxy(context.Background(), addr, token)
	if r.Err != "" || r.Percent != 100 || r.Clients != 3 || !r.Draining {
		t.Errorf("with the token: %+v", r)
	}
	v := finishVerdict{Ready: true}
	proxyChecks(&v, ramp.Config{Percent: 100}, 1, []proxyRead{r})
	if !v.Ready || !strings.Contains(strings.Join(v.Notes, "\n"), addr+" 3 draining") {
		t.Errorf("verdict %+v", v)
	}
}

type emptyStore struct{}

func (emptyStore) Snapshot(context.Context) (pin.Snapshot, error) { return pin.Snapshot{}, nil }
