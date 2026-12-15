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
	steps := fs.String("steps", "1,5,25,50,100", "ramp percentages in the order you will set them, rising")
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
		fmt.Fprintln(os.Stderr, "usage: walpin plan (-tenants A,B | -tenants-file FILE) [-migration-id ID] [-steps 1,5,25,100] [-ramp-file FILE] [-list N] [-json] [-blue DSN -green DSN [check flags]]")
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
	pl, err := plan.Build(*migration, names, percents, cfg.Overrides)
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
		proxyRole: *proxyRole, allowed: allowed, warnBytes: warnBytes,
		blueStandby: *blueStandby, greenStandby: *greenStandby,
	})
	return printVerdict(worst)
}

func printPlan(pl *plan.Plan, list int) {
	fmt.Printf("walpin plan: migration id %q, %d tenants\n\n", pl.Migration, pl.Tenants)
	if len(pl.StartGreen) > 0 {
		fmt.Printf("fixed to green by the ramp file (already there before step 1): %s\n", join(pl.StartGreen, list))
	}
	if len(pl.NeverMove) > 0 {
		fmt.Printf("fixed to blue by the ramp file (never move): %s\n", join(pl.NeverMove, list))
	}
	if len(pl.StartGreen)+len(pl.NeverMove) > 0 {
		fmt.Println()
	}
	fmt.Printf("%-5s %-6s %-9s %-9s %s\n", "step", "ramp", "moves", "on green", "tenants that move")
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
