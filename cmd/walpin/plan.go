package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/plan"
	"github.com/apjapj/walpin/internal/ramp"
)

// planCmd is "walpin plan": before a migration starts, say which tenants each
// ramp step would move, and (with connection strings) run the checks.
func planCmd(args []string) int {
	fs := flag.NewFlagSet("plan", flag.ExitOnError)
	tenants := fs.String("tenants", envOr("WALPIN_TENANTS", ""), "comma-separated tenant names, as for the proxy (env WALPIN_TENANTS)")
	tenantsFile := fs.String("tenants-file", envOr("WALPIN_TENANTS_FILE", ""), "file of tenant names, as for the proxy (env WALPIN_TENANTS_FILE)")
	migration := fs.String("migration-id", "default", "the proxies' -migration-id: it decides the order")
	steps := fs.String("steps", "", "ramp percentages in the order you will set them (default 1,5,25,50,100; with -back 75,50,25,0)")
	back := fs.Bool("back", false, "plan the way back to blue: the steps fall")
	from := fs.Int("from", -1, "the ramp percentage in force now, which places tenants with no pin (default 0, or 100 with -back)")
	store := addStoreFlags(fs)
	rampFile := fs.String("ramp-file", "", "the proxies' ramp file: only its \"tenant = blue|green\" lines are used")
	list := fs.Int("list", 5, "tenants named per step (0 names none, -1 all)")
	asJSON := fs.Bool("json", false, "print JSON (every tenant named)")
	blue := fs.String("blue", "", "connection string for blue; with -green, also runs the checks of \"walpin check\" (env WALPIN_BLUE)")
	green := fs.String("green", "", "connection string for green (env WALPIN_GREEN)")
	blueSlot := fs.String("blue-slot", "from_blue", "slot on blue used by green's subscription")
	greenSlot := fs.String("green-slot", "from_green", "slot on green used by blue's subscription")
	proxyRole := fs.String("proxy-role", "", "role the proxy connects as, for the checks")
	runnerRole := fs.String("runner-role", "", "role the runner connects as, for the checks")
	allowRole := fs.String("allow-role", "", "comma-separated roles also allowed to connect, for the checks")
	blueStandby := fs.String("blue-standby", "", "connection string for a standby of blue, for the checks (env WALPIN_BLUE_STANDBY)")
	greenStandby := fs.String("green-standby", "", "connection string for a standby of green (env WALPIN_GREEN_STANDBY)")
	fs.Parse(args)
	usage := func(msg string) int {
		if msg != "" {
			fmt.Fprintln(os.Stderr, "walpin plan:", msg)
		}
		fmt.Fprintln(os.Stderr, "usage: walpin plan (-tenants A,B | -tenants-file FILE) [-migration-id ID] [-steps 1,5,25,100] [-back] [-from PCT] [-ramp-file FILE] [-store PATH | -store-dsn DSN] [-list N] [-json] [-blue DSN -green DSN [check flags]]")
		return 2
	}
	// Not flag defaults: usage output would print them, passwords included.
	for _, e := range []struct {
		v   *string
		env string
	}{{blue, "WALPIN_BLUE"}, {green, "WALPIN_GREEN"}, {blueStandby, "WALPIN_BLUE_STANDBY"}, {greenStandby, "WALPIN_GREEN_STANDBY"}} {
		if *e.v == "" {
			*e.v = os.Getenv(e.env)
		}
	}
	if (*tenants == "") == (*tenantsFile == "") {
		return usage("give -tenants or -tenants-file, not both and not neither")
	}
	if (*blue == "") != (*green == "") {
		return usage("give both -blue and -green, or neither")
	}
	if *store.dsn == "" {
		*store.dsn = os.Getenv("WALPIN_STORE_DSN")
	}
	useStore := *store.path != "" || *store.dsn != ""
	if useStore {
		if err := store.check(); err != nil {
			return usage(err.Error())
		}
	}
	if *steps == "" {
		*steps = "1,5,25,50,100"
		if *back {
			*steps = "75,50,25,0"
		}
	}
	var names []string
	if *tenantsFile != "" {
		var err error
		if names, err = readTenants(*tenantsFile); err != nil {
			fmt.Fprintln(os.Stderr, "walpin plan:", err)
			return 2
		}
	} else {
		for _, n := range strings.Split(*tenants, ",") {
			if n = strings.TrimSpace(n); n != "" {
				names = append(names, n)
			}
		}
	}
	var percents []int
	for _, f := range strings.Split(*steps, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(f), "%")))
		if err != nil {
			return usage(fmt.Sprintf("-steps: %q is not a whole number", f))
		}
		percents = append(percents, n)
	}
	var cfg ramp.Config
	if *rampFile != "" {
		text, err := os.ReadFile(*rampFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, "walpin plan:", err)
			return 2
		}
		if cfg, err = ramp.Parse(string(text)); err != nil {
			fmt.Fprintln(os.Stderr, "walpin plan: ramp file:", err)
			return 2
		}
	}
	if *from < 0 && *rampFile != "" && useStore {
		// With a store the tenants that have no pin sit where the proxies' ramp puts them.
		*from = cfg.Percent
	}
	opts := plan.Options{Migration: *migration, Tenants: names, Steps: percents, Overrides: cfg.Overrides, Back: *back, From: *from}
	if useStore {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		s, err := store.open(ctx, 0)
		if err == nil {
			var snap pin.Snapshot
			if snap, err = s.Snapshot(ctx); err == nil {
				opts.Pins = snap.Pins
				if opts.Pins == nil {
					opts.Pins = []pin.PinInfo{}
				}
			}
			s.Close()
		}
		cancel()
		if err != nil {
			fmt.Fprintln(os.Stderr, "walpin plan:", err)
			return 1
		}
	}
	pl, err := plan.Build(opts)
	if err != nil {
		return usage(err.Error())
	}
	if *asJSON {
		out, _ := json.MarshalIndent(pl, "", "  ")
		fmt.Println(string(out))
	} else {
		printPlan(pl, *list)
	}
	if *blue == "" {
		return 0
	}
	var allowed []string
	for _, r := range append([]string{*proxyRole, *runnerRole}, strings.Split(*allowRole, ",")...) {
		if r = strings.TrimSpace(r); r != "" {
			allowed = append(allowed, r)
		}
	}
	warnBytes, _ := parseBytes("1GiB")
	fmt.Println("\nchecks (as walpin check):")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	worst := runChecks(ctx, checkParams{
		blue: *blue, green: *green, blueSlot: *blueSlot, greenSlot: *greenSlot,
		proxyRole: *proxyRole, runnerRole: *runnerRole, allowed: allowed, warnBytes: warnBytes,
		blueStandby: *blueStandby, greenStandby: *greenStandby, store: store, useStore: useStore,
	})
	return printVerdict(worst)
}

func printPlan(pl *plan.Plan, list int) {
	way := "to green"
	if pl.Back {
		way = "back to blue"
	}
	fmt.Printf("walpin plan: migration id %q, %d tenants, moving %s from a ramp of %d%%\n\n", pl.Migration, pl.Tenants, way, pl.From)
	if len(pl.StartGreen) > 0 {
		fmt.Printf("fixed to green by the ramp file: %s\n", join(pl.StartGreen, list))
	}
	if len(pl.NeverMove) > 0 {
		fmt.Printf("fixed to blue by the ramp file: %s\n", join(pl.NeverMove, list))
	}
	if pd := pl.Pinned; pd != nil {
		fmt.Printf("pinned in the store now: %d (%d on blue, %d on green)\n", pd.Total, pd.OnBlue, pd.OnGreen)
		if len(pd.Waiting) > 0 {
			fmt.Printf("  waiting for the other cluster to confirm a write: %d: %s\n", len(pd.Waiting), join(pd.Waiting, list))
		}
		if len(pd.InFlight) > 0 {
			fmt.Printf("  with a transaction in flight: %d: %s\n", len(pd.InFlight), join(pd.InFlight, list))
		}
	}
	fmt.Printf("on green before step 1: %d\n\n", pl.StartGreenN)
	col := "tenants that move to green"
	if pl.Back {
		col = "tenants that move back to blue"
	}
	fmt.Printf("%-5s %-6s %-9s %-9s %s\n", "step", "ramp", "moves", "on green", col)
	for i, st := range pl.Steps {
		fmt.Printf("%-5d %-6s %-9d %-9d %s\n", i+1, fmt.Sprintf("%d%%", st.Percent), len(st.Moves), st.OnGreen, join(st.Moves, list))
	}
	fmt.Printf("\non blue at the end: %d\n", pl.FinalBlue)
	for _, n := range pl.Notes {
		fmt.Println("note:", n)
	}
	if len(pl.Unknown) > 0 {
		fmt.Println("note: not in the tenant list:", join(pl.Unknown, list))
	}
}

// join names the first n of names (all if n < 0, none if n == 0).
func join(names []string, n int) string {
	switch {
	case n == 0 || len(names) == 0:
		return ""
	case n < 0 || len(names) <= n:
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:n], ", ") + fmt.Sprintf(" and %d more", len(names)-n)
}
