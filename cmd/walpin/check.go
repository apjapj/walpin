package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/check"
	"github.com/apjapj/walpin/internal/pin"
)

// checkCmd is "walpin check": look at both clusters before relying on them.
func checkCmd(args []string) int {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	blue := fs.String("blue", "", "connection string for blue (env WALPIN_BLUE)")
	green := fs.String("green", "", "connection string for green (env WALPIN_GREEN)")
	blueSlot := fs.String("blue-slot", "from_blue", "slot on blue used by green's subscription")
	greenSlot := fs.String("green-slot", "from_green", "slot on green used by blue's subscription")
	proxyRole := fs.String("proxy-role", "", "role the proxy connects as; checks what its clients could do to the guard")
	runnerRole := fs.String("runner-role", "", "role the runner connects as; not reported as a writer that bypasses the proxy")
	allowRole := fs.String("allow-role", "", "comma-separated roles also allowed to connect (read-only jobs, monitoring)")
	walWarn := fs.String("wal-warn", "1GiB", "warn when a replication slot retains more WAL than this (0 turns it off)")
	walFail := fs.String("wal-fail", "0", "fail when a replication slot retains more WAL than this (0 turns it off)")
	blueStandby := fs.String("blue-standby", "", "connection string for a standby of blue; checks it would take over blue's slot (env WALPIN_BLUE_STANDBY)")
	greenStandby := fs.String("green-standby", "", "connection string for a standby of green (env WALPIN_GREEN_STANDBY)")
	fs.Parse(args)
	if *blue == "" {
		*blue = os.Getenv("WALPIN_BLUE")
	}
	if *green == "" {
		*green = os.Getenv("WALPIN_GREEN")
	}
	if *blueStandby == "" {
		*blueStandby = os.Getenv("WALPIN_BLUE_STANDBY")
	}
	if *greenStandby == "" {
		*greenStandby = os.Getenv("WALPIN_GREEN_STANDBY")
	}
	if *blue == "" || *green == "" {
		fmt.Fprintln(os.Stderr, "usage: walpin check -blue DSN -green DSN [-blue-slot NAME] [-green-slot NAME] [-proxy-role NAME] [-runner-role NAME] [-allow-role A,B] [-wal-warn SIZE] [-wal-fail SIZE] [-blue-standby DSN] [-green-standby DSN]")
		return 2
	}
	warnBytes, err := parseBytes(*walWarn)
	if err != nil {
		fmt.Fprintln(os.Stderr, "walpin check: -wal-warn:", err)
		return 2
	}
	failBytes, err := parseBytes(*walFail)
	if err != nil {
		fmt.Fprintln(os.Stderr, "walpin check: -wal-fail:", err)
		return 2
	}
	var allowed []string
	for _, r := range append([]string{*proxyRole, *runnerRole}, strings.Split(*allowRole, ",")...) {
		if r = strings.TrimSpace(r); r != "" {
			allowed = append(allowed, r)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	worst := runChecks(ctx, checkParams{
		blue: *blue, green: *green, blueSlot: *blueSlot, greenSlot: *greenSlot,
		proxyRole: *proxyRole, allowed: allowed, warnBytes: warnBytes, failBytes: failBytes,
		blueStandby: *blueStandby, greenStandby: *greenStandby,
	})
	return printVerdict(worst)
}

// checkParams is what runChecks needs, shared by "walpin check" and "walpin plan".
type checkParams struct {
	blue, green, blueSlot, greenSlot string
	proxyRole                        string
	allowed                          []string
	warnBytes, failBytes             int64
	blueStandby, greenStandby        string
}

// printVerdict prints the closing line and returns the exit code.
func printVerdict(worst check.Level) int {
	switch worst {
	case check.Fail:
		fmt.Println("\nnot ready: fix the FAIL lines")
		return 1
	case check.Warn:
		fmt.Println("\nready, with warnings")
	default:
		fmt.Println("\nready")
	}
	return 0
}

// runChecks connects to both clusters (and any standby), prints every finding
// and returns the worst level.
func runChecks(ctx context.Context, p checkParams) check.Level {
	worst := check.OK
	show := func(rs []check.Result) {
		for _, r := range rs {
			fmt.Printf("%-5s %-8s %s\n", r.Cluster, r.Level, r.Message)
		}
		if w := check.Worst(rs); w > worst {
			worst = w
		}
	}
	conns := map[pin.Cluster]*pgx.Conn{}
	for _, c := range []struct {
		cl  pin.Cluster
		dsn string
	}{{pin.Blue, p.blue}, {pin.Green, p.green}} {
		conn, err := pgx.Connect(ctx, c.dsn)
		if err != nil {
			// The message may echo the connection string's parts; say only that it failed.
			show([]check.Result{{Cluster: c.cl, Level: check.Fail, Message: "cannot connect (check host, port, user and password)"}})
			continue
		}
		defer conn.Close(ctx)
		conns[c.cl] = conn
	}
	slots := map[pin.Cluster]string{pin.Blue: p.blueSlot, pin.Green: p.greenSlot}
	standbys := map[pin.Cluster]string{pin.Blue: p.blueStandby, pin.Green: p.greenStandby}
	for _, cl := range []pin.Cluster{pin.Blue, pin.Green} {
		conn := conns[cl]
		if conn == nil {
			continue
		}
		rs := check.Cluster(ctx, cl, conn, slots[cl])
		if p.proxyRole == "" {
			rs = append(rs, check.Result{Cluster: cl, Level: check.Warn, Message: "proxy role not checked (give -proxy-role)"})
		} else {
			rs = append(rs, check.ProxyRole(ctx, cl, conn, p.proxyRole)...)
		}
		rs = append(rs, check.Tables(ctx, cl, conn)...)
		rs = append(rs, check.LargeObjects(ctx, cl, conn)...)
		rs = append(rs, check.SlotWAL(ctx, cl, conn, p.warnBytes, p.failBytes)...)
		rs = append(rs, check.OtherWriters(ctx, cl, conn, p.allowed)...)
		rs = append(rs, check.FailoverSlot(ctx, cl, conn, slots[cl])...)
		if dsn := standbys[cl]; dsn != "" {
			sb, err := pgx.Connect(ctx, dsn)
			if err != nil {
				rs = append(rs, check.Result{Cluster: cl, Level: check.Warn, Message: "cannot connect to its standby (check host, port, user and password)"})
			} else {
				rs = append(rs, check.StandbyReady(ctx, cl, sb, slots[cl])...)
				sb.Close(ctx)
			}
		}
		show(rs)
	}
	if conns[pin.Blue] != nil && conns[pin.Green] != nil {
		show(check.Sequences(ctx, conns[pin.Blue], conns[pin.Green]))
	}
	return worst
}

// parseBytes reads a size such as 0, 500000, 512MiB or 1GiB.
func parseBytes(s string) (int64, error) {
	s = strings.TrimSpace(s)
	mult := int64(1)
	for _, u := range []struct {
		suffix string
		mult   int64
	}{{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"TiB", 1 << 40}} {
		if strings.HasSuffix(s, u.suffix) {
			s, mult = strings.TrimSpace(strings.TrimSuffix(s, u.suffix)), u.mult
			break
		}
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("want a size such as 0, 512MiB or 1GiB")
	}
	return int64(n * float64(mult)), nil
}
