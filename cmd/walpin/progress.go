package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/apjapj/walpin/internal/obs"
	"github.com/apjapj/walpin/internal/pg"
	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/pin/postgres"
	"github.com/apjapj/walpin/internal/ramp"
)

// heldGroup is the tenants that are not where the ramp wants them, for one reason.
type heldGroup struct {
	State   string   `json:"state"`
	Count   int      `json:"count"`
	Tenants []string `json:"tenants"`
	// Behind is the largest number of bytes the other cluster still has to confirm, if positions were read.
	Behind int64 `json:"behind_bytes,omitempty"`
}

// progress is how far a migration has got: where the ramp wants each tenant,
// and which tenants a pin still holds on the other cluster, and why.
type progress struct {
	Ramp    string `json:"ramp"`
	Paused  bool   `json:"paused,omitempty"`
	Tenants int    `json:"tenants"`
	// OnGreen and OnBlue count tenants that are where the ramp wants them.
	OnGreen int `json:"on_green"`
	OnBlue  int `json:"on_blue"`
	// ToGreen and ToBlue are tenants the ramp wants on that cluster while a pin keeps them on the other.
	ToGreen []heldGroup `json:"waiting_to_move_to_green"`
	ToBlue  []heldGroup `json:"waiting_to_move_to_blue"`
	// Unknown counts pins of tenants that are not in the tenant list.
	Unknown int `json:"pins_not_in_tenant_list"`
}

func (p progress) held(g []heldGroup) (n int) {
	for _, h := range g {
		n += h.Count
	}
	return n
}

// buildProgress places every tenant. A tenant with a pin is on the pin's owner;
// one without is where the ramp sends it.
func buildProgress(cfg ramp.Config, migration string, tenants []string, pins []pin.PinInfo, confirmed map[pin.Cluster]pin.LSN, now time.Time) progress {
	p := progress{Ramp: cfg.Describe(), Tenants: len(tenants)}
	byTenant := make(map[string]pin.PinInfo, len(pins))
	for _, pi := range pins {
		byTenant[pi.Tenant] = pi
	}
	groups := map[pin.Cluster]map[string]*heldGroup{pin.Blue: {}, pin.Green: {}}
	listed := make(map[string]bool, len(tenants))
	for _, t := range tenants {
		listed[t] = true
		want := cfg.Preferred(migration, t)
		pi, pinned := byTenant[t]
		if !pinned || pi.Owner == want {
			if want == pin.Green {
				p.OnGreen++
			} else {
				p.OnBlue++
			}
			continue
		}
		state := pinState(pi, confirmed, now)
		if state == "can be released" {
			state = "ready: the runner releases it on its next pass"
		}
		g := groups[want][state]
		if g == nil {
			g = &heldGroup{State: state}
			groups[want][state] = g
		}
		g.Count++
		g.Tenants = append(g.Tenants, t)
		if c, ok := confirmed[pi.Owner]; ok && pi.LSN > c && int64(pi.LSN-c) > g.Behind {
			g.Behind = int64(pi.LSN - c)
		}
	}
	for _, pi := range pins {
		if !listed[pi.Tenant] {
			p.Unknown++
		}
	}
	flat := func(m map[string]*heldGroup) []heldGroup {
		out := make([]heldGroup, 0, len(m))
		for _, g := range m {
			sort.Strings(g.Tenants)
			out = append(out, *g)
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].Count != out[j].Count {
				return out[i].Count > out[j].Count
			}
			return out[i].State < out[j].State
		})
		return out
	}
	p.ToGreen, p.ToBlue = flat(groups[pin.Green]), flat(groups[pin.Blue])
	return p
}

func printProgress(w io.Writer, p progress, list int) {
	fmt.Fprintf(w, "Ramp: %s", p.Ramp)
	if p.Paused {
		fmt.Fprint(w, " (paused)")
	}
	fmt.Fprintf(w, "\nTenants: %d\n", p.Tenants)
	fmt.Fprintf(w, "  where the ramp wants them: %d on green, %d on blue\n", p.OnGreen, p.OnBlue)
	for _, side := range []struct {
		to string
		g  []heldGroup
	}{{"green", p.ToGreen}, {"blue", p.ToBlue}} {
		if n := p.held(side.g); n > 0 {
			fmt.Fprintf(w, "  waiting to move to %s: %d\n", side.to, n)
			for _, g := range side.g {
				fmt.Fprintf(w, "    %s: %d", g.State, g.Count)
				if g.Behind > 0 {
					fmt.Fprintf(w, ", furthest %d bytes behind", g.Behind)
				}
				if names := join(g.Tenants, list); names != "" {
					fmt.Fprintf(w, " (%s)", names)
				}
				fmt.Fprintln(w)
			}
		}
	}
	if p.held(p.ToGreen)+p.held(p.ToBlue) == 0 {
		fmt.Fprintln(w, "  every tenant is where the ramp wants it")
	}
	if p.Unknown > 0 {
		fmt.Fprintf(w, "  pins of tenants not in the tenant list: %d\n", p.Unknown)
	}
}

// progressFlags are shared by "walpin progress" and "walpin top".
type progressFlags struct {
	store                            storeFlags
	tenants, tenantsFile, migration  *string
	rampFile                         *string
	percent                          *int
	blue, green, blueSlot, greenSlot *string
}

func addProgressFlags(fs *flag.FlagSet) progressFlags {
	return progressFlags{
		store:       addStoreFlags(fs),
		tenants:     fs.String("tenants", envOr("WALPIN_TENANTS", ""), "comma-separated tenant names, as for the proxy (env WALPIN_TENANTS)"),
		tenantsFile: fs.String("tenants-file", envOr("WALPIN_TENANTS_FILE", ""), "file of tenant names, as for the proxy (env WALPIN_TENANTS_FILE)"),
		migration:   fs.String("migration-id", "default", "the proxies' -migration-id"),
		rampFile:    fs.String("ramp-file", "", "the proxies' ramp file (default: the ramp kept in a PostgreSQL pin store)"),
		percent:     fs.Int("percent", -1, "the ramp percentage, if there is neither a ramp file nor a ramp in the store"),
		blue:        fs.String("blue", "", "connection string for blue; with -green, shows how far behind each waiting tenant is (env WALPIN_BLUE)"),
		green:       fs.String("green", "", "connection string for green (env WALPIN_GREEN)"),
		blueSlot:    fs.String("blue-slot", "from_blue", "slot on blue used by green's subscription"),
		greenSlot:   fs.String("green-slot", "from_green", "slot on green used by blue's subscription"),
	}
}

// view is everything one reading of the store and the clusters gives.
type view struct {
	prog      progress
	snap      pin.Snapshot
	confirmed map[pin.Cluster]pin.LSN
	errs      map[pin.Cluster]error
	health    string // a problem on the store server, or ""
	haveList  bool
}

// source is an open store and, if asked for, the clusters.
type source struct {
	f     progressFlags
	s     pinStore
	pos   obs.Positions
	names []string
	close func()
}

func (f progressFlags) open(ctx context.Context) (*source, error) {
	if *f.blue == "" {
		*f.blue = os.Getenv("WALPIN_BLUE")
	}
	if *f.green == "" {
		*f.green = os.Getenv("WALPIN_GREEN")
	}
	if *f.store.dsn == "" {
		*f.store.dsn = os.Getenv("WALPIN_STORE_DSN")
	}
	if err := f.store.check(); err != nil {
		return nil, err
	}
	if (*f.blue == "") != (*f.green == "") {
		return nil, fmt.Errorf("give both -blue and -green, or neither")
	}
	src := &source{f: f}
	if *f.tenantsFile != "" {
		var err error
		if src.names, err = readTenants(*f.tenantsFile); err != nil {
			return nil, err
		}
	} else {
		for _, n := range strings.Split(*f.tenants, ",") {
			if n = strings.TrimSpace(n); n != "" {
				src.names = append(src.names, n)
			}
		}
	}
	s, err := f.store.open(ctx, 0)
	if err != nil {
		return nil, err
	}
	src.s, src.close = s, func() { s.Close() }
	if *f.blue != "" {
		c, err := pg.Open(ctx, pg.Config{BlueDSN: *f.blue, GreenDSN: *f.green, Slots: map[pin.Cluster]string{pin.Blue: *f.blueSlot, pin.Green: *f.greenSlot}})
		if err != nil {
			s.Close()
			return nil, err
		}
		src.pos, src.close = c, func() { c.Close(); s.Close() }
	}
	return src, nil
}

// config finds the ramp: the file, else the one in the store, else -percent.
func (src *source) config(ctx context.Context) (cfg ramp.Config, paused bool, err error) {
	f := src.f
	if *f.rampFile != "" {
		text, err := os.ReadFile(*f.rampFile)
		if err != nil {
			return cfg, false, err
		}
		cfg, err = ramp.Parse(string(text))
		return cfg, false, err
	}
	if rs, ok := src.s.(rampStore); ok {
		st, found, err := rs.RampGet(ctx)
		if err != nil {
			return cfg, false, err
		}
		if found {
			cfg, err = ramp.Parse(st.Config)
			return cfg, st.Paused, err
		}
	}
	if *f.percent < 0 || *f.percent > 100 {
		return cfg, false, fmt.Errorf("no ramp found: give -ramp-file, or -percent 0 to 100")
	}
	return ramp.Config{Percent: *f.percent}, false, nil
}

func (src *source) read(ctx context.Context) (view, error) {
	var v view
	cfg, paused, err := src.config(ctx)
	if err != nil {
		return v, err
	}
	if v.snap, err = src.s.Snapshot(ctx); err != nil {
		return v, err
	}
	v.confirmed, v.errs = obs.Confirmed(ctx, src.pos)
	names := src.names
	v.haveList = len(names) > 0
	if !v.haveList {
		// Without a tenant list only the pinned tenants are known.
		for _, p := range v.snap.Pins {
			names = append(names, p.Tenant)
		}
	}
	v.prog = buildProgress(cfg, *src.f.migration, names, v.snap.Pins, v.confirmed, time.Now())
	v.prog.Paused = paused
	if h, ok := src.s.(interface {
		Health(context.Context) (postgres.Health, error)
	}); ok {
		if hh, err := h.Health(ctx); err == nil {
			v.health = hh.Problem()
		}
	}
	return v, nil
}

// progressCmd is "walpin progress": how far the migration has got.
func progressCmd(args []string) int {
	fs := flag.NewFlagSet("progress", flag.ExitOnError)
	f := addProgressFlags(fs)
	list := fs.Int("list", 5, "tenants named per reason (0 names none, -1 all)")
	asJSON := fs.Bool("json", false, "print JSON (every tenant named)")
	fs.Parse(args)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	src, err := f.open(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "walpin progress:", err)
		fmt.Fprintln(os.Stderr, "usage: walpin progress (-store PATH | -store-dsn DSN) (-tenants A,B | -tenants-file FILE) [-ramp-file FILE | -percent N] [-blue DSN -green DSN] [-json]")
		return 2
	}
	defer src.close()
	v, err := src.read(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "walpin progress:", err)
		return 1
	}
	if *asJSON {
		out, _ := json.MarshalIndent(v.prog, "", "  ")
		fmt.Println(string(out))
		return 0
	}
	if !v.haveList {
		fmt.Println("No tenant list given (-tenants or -tenants-file): only tenants that have a pin are counted.")
	}
	printProgress(os.Stdout, v.prog, *list)
	return 0
}

// printTop is one screen of "walpin top": the progress, the store's health, the
// busiest pins and the proxies.
func printTop(w io.Writer, v view, n int, now time.Time) {
	fmt.Fprintf(w, "walpin %s   %s\n\n", versionString(), now.Format("15:04:05"))
	printProgress(w, v.prog, 3)
	if v.health != "" {
		fmt.Fprintf(w, "\nPin store: %s\n", v.health)
	}
	for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
		if e := v.errs[c]; e != nil {
			fmt.Fprintf(w, "\n%s: cannot read its position: %v\n", c, e)
		}
	}
	pins := append([]pin.PinInfo(nil), v.snap.Pins...)
	behind := func(p pin.PinInfo) int64 {
		if c, ok := v.confirmed[p.Owner]; ok && p.LSN > c {
			return int64(p.LSN - c)
		}
		return 0
	}
	sort.SliceStable(pins, func(i, j int) bool {
		if pins[i].InFlight != pins[j].InFlight {
			return pins[i].InFlight > pins[j].InFlight
		}
		if bi, bj := behind(pins[i]), behind(pins[j]); bi != bj {
			return bi > bj
		}
		return pins[i].Tenant < pins[j].Tenant
	})
	inFlight := 0
	for _, p := range pins {
		inFlight += p.InFlight
	}
	fmt.Fprintf(w, "\nPins: %d, transactions in flight: %d\n", len(pins), inFlight)
	if len(pins) > 0 {
		tw := tabwriter.NewWriter(w, 2, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "TENANT\tOWNER\tIN FLIGHT\tWAITING\tLAST WRITE\tSTATE")
		for i, p := range pins {
			if i == n {
				break
			}
			wait := "-"
			if b := behind(p); b > 0 {
				wait = fmt.Sprintf("%d bytes", b)
			}
			fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%s\n", p.Tenant, p.Owner, p.InFlight, wait, ago(p.LastWrite, now), pinState(p, v.confirmed, now))
		}
		tw.Flush()
		if len(pins) > n {
			fmt.Fprintf(w, "  and %d more\n", len(pins)-n)
		}
	}
	fmt.Fprintf(w, "\nProxies: %d\n", len(v.snap.Holders))
	if len(v.snap.Holders) > 0 {
		tw := tabwriter.NewWriter(w, 2, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tVERSION\tSTATE\tIN FLIGHT\tOLDEST BEGAN")
		for _, h := range v.snap.Holders {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", h.ID, holderVersion(h), holderState(h, now), h.InFlight, ago(h.OldestBegan, now))
		}
		tw.Flush()
	}
}

// topCmd is "walpin top": the same reading again and again, on one screen.
func topCmd(args []string) int {
	fs := flag.NewFlagSet("top", flag.ExitOnError)
	f := addProgressFlags(fs)
	every := fs.Duration("every", 2*time.Second, "time between readings")
	n := fs.Int("n", 15, "pins shown, busiest first")
	once := fs.Bool("once", false, "print one reading and exit")
	fs.Parse(args)
	ctx := context.Background()
	octx, cancel := context.WithTimeout(ctx, 20*time.Second)
	src, err := f.open(octx)
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "walpin top:", err)
		fmt.Fprintln(os.Stderr, "usage: walpin top (-store PATH | -store-dsn DSN) [-tenants A,B | -tenants-file FILE] [-ramp-file FILE | -percent N] [-blue DSN -green DSN] [-every 2s] [-n 15] [-once]")
		return 2
	}
	defer src.close()
	if *every < 200*time.Millisecond {
		*every = 200 * time.Millisecond
	}
	for {
		rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		v, err := src.read(rctx)
		cancel()
		if !*once {
			fmt.Print("\x1b[H\x1b[2J") // cursor home, clear the screen
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "walpin top:", err)
			if *once {
				return 1
			}
		} else {
			printTop(os.Stdout, v, *n, time.Now())
		}
		if *once {
			return 0
		}
		time.Sleep(*every)
	}
}
