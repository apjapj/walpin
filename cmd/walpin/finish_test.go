package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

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
