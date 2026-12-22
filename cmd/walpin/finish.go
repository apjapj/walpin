package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/ramp"
)

// finishCheck is one thing that has to be true before applications may
// connect to the remaining cluster without walpin.
type finishCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// finishVerdict is the answer of "walpin finish".
type finishVerdict struct {
	To     pin.Cluster   `json:"to"`
	Ready  bool          `json:"ready"`
	Checks []finishCheck `json:"checks"`
	Notes  []string      `json:"notes,omitempty"`
	// Proxies is what each address given with -proxies said.
	Proxies []proxyRead `json:"proxies,omitempty"`
}

// finishChecks decides whether every tenant is on `to` and will stay there:
// the ramp sends all of them there, no pin holds one on the other cluster, and
// no drain is moving one. It reads; it changes nothing.
func finishChecks(cfg ramp.Config, paused bool, to pin.Cluster, pins []pin.PinInfo, rampFromFile bool, list int) finishVerdict {
	v := finishVerdict{To: to}
	add := func(name string, ok bool, detail string) {
		v.Checks = append(v.Checks, finishCheck{name, ok, detail})
	}
	other := pin.Blue
	want := 100
	if to == pin.Blue {
		other, want = pin.Green, 0
	}

	add("the ramp sends every tenant to "+string(to), cfg.Percent == want,
		fmt.Sprintf("the ramp is at %d%%; %s needs %d%%", cfg.Percent, to, want))
	var fixed []string
	for t, c := range cfg.Overrides {
		if c == other {
			fixed = append(fixed, t)
		}
	}
	sort.Strings(fixed)
	d := "none"
	if len(fixed) > 0 {
		d = fmt.Sprintf("%d: %s", len(fixed), join(fixed, list))
	}
	add("no tenant is fixed to "+string(other), len(fixed) == 0, d)

	var held, flying, draining []string
	inFlight := 0
	for _, p := range pins {
		if !p.DrainUntil.IsZero() {
			draining = append(draining, p.Tenant)
		}
		if p.Owner != other {
			continue
		}
		held = append(held, p.Tenant)
		if p.InFlight > 0 {
			flying = append(flying, p.Tenant)
			inFlight += p.InFlight
		}
	}
	sort.Strings(held)
	sort.Strings(flying)
	sort.Strings(draining)
	d = "none"
	if len(held) > 0 {
		d = fmt.Sprintf("%d: %s", len(held), join(held, list))
	}
	add("no pin holds a tenant on "+string(other), len(held) == 0, d)
	d = "none"
	if inFlight > 0 {
		d = fmt.Sprintf("%d, of %d tenants: %s", inFlight, len(flying), join(flying, list))
	}
	add("no transaction is in flight on "+string(other), inFlight == 0, d)
	d = "none"
	if len(draining) > 0 {
		d = fmt.Sprintf("%d: %s", len(draining), join(draining, list))
	}
	add("no drain is running", len(draining) == 0, d)

	v.Ready = true
	for _, c := range v.Checks {
		v.Ready = v.Ready && c.OK
	}
	if paused {
		v.Notes = append(v.Notes, "the ramp in the store is paused: it stays where it is until someone resumes it")
	}
	if rampFromFile {
		v.Notes = append(v.Notes, "the ramp was read from the file you gave: every proxy must have loaded the same file. Give -proxies (their -metrics-listen addresses) to have that checked")
	}
	return v
}

// proxyRead is what one proxy's metrics address said, or why it could not be read.
type proxyRead struct {
	Addr      string `json:"addr"`
	Err       string `json:"error,omitempty"`
	Percent   int    `json:"ramp_percent"`
	Overrides int    `json:"ramp_overrides"`
	Clients   int    `json:"client_connections"`
}

// readProxy fetches http://addr/metrics and takes the ramp the proxy runs and
// the number of clients logged in to it.
func readProxy(ctx context.Context, addr string) proxyRead {
	r := proxyRead{Addr: addr, Percent: -1, Overrides: -1, Clients: -1}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/metrics", nil)
	if err != nil {
		r.Err = err.Error()
		return r
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.Err = err.Error()
		return r
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		r.Err = "HTTP " + resp.Status
		return r
	}
	parseProxyMetrics(resp.Body, &r)
	return r
}

func parseProxyMetrics(body io.Reader, r *proxyRead) {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		name, val, ok := strings.Cut(sc.Text(), " ")
		if !ok {
			continue
		}
		var dst *int
		switch name {
		case "walpin_ramp_percent":
			dst = &r.Percent
		case "walpin_ramp_overrides":
			dst = &r.Overrides
		case "walpin_proxy_client_connections":
			dst = &r.Clients
		}
		if dst != nil {
			if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil {
				*dst = n
			}
		}
	}
	if r.Err == "" && r.Percent < 0 {
		r.Err = "no walpin_ramp_percent there: is it a walpin proxy's -metrics-listen address?"
	}
}

// proxyChecks adds what the proxies themselves say to the verdict: each one
// named must run the ramp the verdict was computed from, and every proxy alive
// in the store must have been named. A proxy that still routes by an older
// ramp sends a tenant with no pin to the other cluster, whatever the file says.
func proxyChecks(v *finishVerdict, cfg ramp.Config, live int, reads []proxyRead) {
	v.Proxies = reads
	var bad []string
	clients, unknown := 0, false
	for _, r := range reads {
		switch {
		case r.Err != "":
			bad = append(bad, r.Addr+" could not be read ("+r.Err+")")
		case r.Percent != cfg.Percent:
			bad = append(bad, fmt.Sprintf("%s runs the ramp at %d%%", r.Addr, r.Percent))
		case r.Overrides != len(cfg.Overrides):
			bad = append(bad, fmt.Sprintf("%s has %d tenants fixed, the ramp read here has %d", r.Addr, r.Overrides, len(cfg.Overrides)))
		}
		if r.Clients >= 0 {
			clients += r.Clients
		} else {
			unknown = true
		}
	}
	d := fmt.Sprintf("all %d at %d%%", len(reads), cfg.Percent)
	if len(bad) > 0 {
		d = strings.Join(bad, "; ")
	}
	ok := len(bad) == 0
	v.Checks = append(v.Checks, finishCheck{"every proxy named runs this ramp", ok, d})
	okAll := len(reads) >= live
	v.Checks = append(v.Checks, finishCheck{"every live proxy was named", okAll,
		fmt.Sprintf("%d named with -proxies, %d alive in the pin store", len(reads), live)})
	v.Ready = v.Ready && ok && okAll
	var per []string
	for _, r := range reads {
		if r.Clients >= 0 {
			per = append(per, fmt.Sprintf("%s %d", r.Addr, r.Clients))
		}
	}
	n := fmt.Sprintf("clients logged in to the proxies: %d (%s)", clients, strings.Join(per, ", "))
	if unknown {
		n += "; at least one proxy did not say (before 0.45.0, or not read)"
	} else if clients == 0 {
		n += ": no application uses them"
	} else {
		n += ": do not stop the proxies yet"
	}
	v.Notes = append(v.Notes, n)
}

func printFinish(w io.Writer, v finishVerdict) {
	for _, c := range v.Checks {
		mark := "ok     "
		if !c.OK {
			mark = "NOT YET"
		}
		fmt.Fprintf(w, "%s  %s: %s\n", mark, c.Name, c.Detail)
	}
	for _, n := range v.Notes {
		fmt.Fprintf(w, "note     %s\n", n)
	}
	fmt.Fprintln(w)
	if !v.Ready {
		fmt.Fprintf(w, "Not yet: keep applications on the proxies. See `walpin progress` for what each tenant waits for.\n")
		return
	}
	other := pin.Blue
	if v.To == pin.Blue {
		other = pin.Green
	}
	fmt.Fprintf(w, "Every tenant is on %s and nothing sends one back.\n", v.To)
	fmt.Fprintf(w, "Applications may now connect to %s directly, while the proxies keep running for those that have not switched.\n", v.To)
	fmt.Fprintf(w, "Do not change the ramp from here on. When no application uses the proxies any more, run this again, then stop\n")
	fmt.Fprintf(w, "the proxies and the runners. %s is no longer a way back once anything writes to %s without walpin.\n", other, v.To)
	fmt.Fprintln(w, "The steps and what was tested: docs/runbook-migration.md.")
}

// finishCmd is "walpin finish": may applications leave the proxies? Exit 0 yes,
// 3 not yet, 1 it could not be read, 2 usage.
func finishCmd(args []string) int {
	fs := flag.NewFlagSet("finish", flag.ExitOnError)
	f := addProgressFlags(fs)
	to := fs.String("to", "green", "the cluster the migration ends on: green, or blue after going back")
	list := fs.Int("list", 5, "tenants named per line (0 names none, -1 all)")
	asJSON := fs.Bool("json", false, "print JSON")
	proxies := fs.String("proxies", "", "comma-separated -metrics-listen addresses of every proxy: checks that each runs this ramp, and counts the clients still logged in")
	fs.Parse(args)
	if *to != "green" && *to != "blue" {
		fmt.Fprintln(os.Stderr, "walpin finish: -to is green or blue")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	src, err := f.open(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "walpin finish:", err)
		fmt.Fprintln(os.Stderr, "usage: walpin finish (-store PATH | -store-dsn DSN) [-to green|blue] [-ramp-file FILE | -percent N] [-proxies HOST:PORT,...] [-json]")
		return 2
	}
	defer src.close()
	cfg, paused, err := src.config(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "walpin finish:", err)
		return 1
	}
	snap, err := src.s.Snapshot(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "walpin finish:", err)
		return 1
	}
	fromFile := *f.rampFile != "" || !storeHasRamp(ctx, src)
	v := finishChecks(cfg, paused, pin.Cluster(*to), snap.Pins, fromFile && *proxies == "", *list)
	if *proxies != "" {
		var reads []proxyRead
		for _, a := range strings.Split(*proxies, ",") {
			if a = strings.TrimSpace(a); a != "" {
				reads = append(reads, readProxy(ctx, a))
			}
		}
		live := 0
		for _, h := range snap.Holders {
			if !h.Reaped && !h.Condemned && h.Until.After(time.Now()) {
				live++
			}
		}
		proxyChecks(&v, cfg, live, reads)
	}
	if *asJSON {
		out, _ := json.MarshalIndent(v, "", "  ")
		fmt.Println(string(out))
	} else {
		printFinish(os.Stdout, v)
	}
	if !v.Ready {
		return 3
	}
	return 0
}

// storeHasRamp reports whether the ramp came from the pin store, which every
// proxy started with -ramp-store follows by itself.
func storeHasRamp(ctx context.Context, src *source) bool {
	rs, ok := src.s.(rampStore)
	if !ok {
		return false
	}
	_, found, err := rs.RampGet(ctx)
	return err == nil && found
}
