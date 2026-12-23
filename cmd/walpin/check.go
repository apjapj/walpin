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
	"github.com/apjapj/walpin/internal/obs"
	"github.com/apjapj/walpin/internal/pg"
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
	runnerRole := fs.String("runner-role", "", "role the runner connects as; checks its grants, and it is not reported as a writer that bypasses the proxy")
	allowRole := fs.String("allow-role", "", "comma-separated roles also allowed to connect (read-only jobs, monitoring)")
	walWarn := fs.String("wal-warn", "1GiB", "warn when a replication slot retains more WAL than this (0 turns it off)")
	walFail := fs.String("wal-fail", "0", "fail when a replication slot retains more WAL than this (0 turns it off)")
	blueStandby := fs.String("blue-standby", "", "connection string for a standby of blue; checks it would take over blue's slot (env WALPIN_BLUE_STANDBY)")
	greenStandby := fs.String("green-standby", "", "connection string for a standby of green (env WALPIN_GREEN_STANDBY)")
	store := addStoreFlags(fs)
	fs.Parse(args)
	useStore := *store.path != "" || *store.dsn != "" || os.Getenv("WALPIN_STORE_DSN") != "" || os.Getenv("WALPIN_STORE") != ""
	if useStore {
		if err := store.check(); err != nil {
			fmt.Fprintln(os.Stderr, "walpin check:", err)
			return 2
		}
	}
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
		fmt.Fprintln(os.Stderr, "usage: walpin check -blue DSN -green DSN [-blue-slot NAME] [-green-slot NAME] [-proxy-role NAME] [-runner-role NAME] [-allow-role A,B] [-wal-warn SIZE] [-wal-fail SIZE] [-blue-standby DSN] [-green-standby DSN] [-store PATH | -store-dsn DSN]")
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
		proxyRole: *proxyRole, runnerRole: *runnerRole, allowed: allowed, warnBytes: warnBytes, failBytes: failBytes,
		blueStandby: *blueStandby, greenStandby: *greenStandby, store: store, useStore: useStore,
	})
	return printVerdict(worst)
}

// checkParams is what runChecks needs, shared by "walpin check" and "walpin plan".
type checkParams struct {
	blue, green, blueSlot, greenSlot string
	proxyRole, runnerRole            string
	allowed                          []string
	warnBytes, failBytes             int64
	blueStandby, greenStandby        string
	// store is checked too when useStore is set.
	store    storeFlags
	useStore bool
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
			rs = append(rs, check.RoleExtras(ctx, cl, conn, "proxy", p.proxyRole)...)
		}
		if p.runnerRole != "" {
			rs = append(rs, check.RunnerRole(ctx, cl, conn, p.runnerRole)...)
			rs = append(rs, check.RoleExtras(ctx, cl, conn, "runner", p.runnerRole)...)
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
	if p.useStore {
		show(storeChecks(ctx, p))
	}
	return worst
}

// storeChecks looks at the pin store: that it opens, which server it is, what
// each cluster has recorded about it and, for PostgreSQL, its standbys.
func storeChecks(ctx context.Context, p checkParams) []check.Result {
	fail := func(msg string) []check.Result {
		// The error may echo parts of a connection string; say only what failed.
		return []check.Result{{Cluster: check.StoreCluster, Level: check.Fail, Message: msg}}
	}
	const standbyMsg = "the store address reaches a standby (recovery is in progress): it is read-only, so no transaction can start. Point -store-dsn at the primary, or list both with target_session_attrs=read-write"
	s, err := p.store.open(ctx, 0)
	if err != nil && strings.Contains(err.Error(), "recovery is in progress") {
		return fail(standbyMsg)
	}
	if err != nil {
		return fail("cannot open the pin store (check -store or -store-dsn, and that the store is initialised: walpin init)")
	}
	defer s.Close()
	if _, err := s.Snapshot(ctx); err != nil {
		return fail("the pin store opens but cannot be read: " + err.Error())
	}
	if *p.store.dsn == "" {
		return check.SQLiteStore(*p.store.path)
	}
	info := check.StoreInfo{}
	if c, err := pg.Open(ctx, pg.Config{BlueDSN: p.blue, GreenDSN: p.green,
		Slots: map[pin.Cluster]string{pin.Blue: p.blueSlot, pin.Green: p.greenSlot}}); err == nil {
		defer c.Close()
		if st, err := obs.ReadStore(ctx, s, c); err == nil && st != nil {
			info.Epoch, info.Records, info.RecordErrs = st.Epoch, st.Records, st.Errs
		} else if err != nil && strings.Contains(err.Error(), "recovery is in progress") {
			return fail(standbyMsg)
		} else if err != nil {
			return fail("cannot read the store's epoch: " + err.Error())
		}
	} else if st, err := obs.ReadStore(ctx, s, nil); err == nil && st != nil {
		info.Epoch = st.Epoch
	}
	conn, err := pgx.Connect(ctx, *p.store.dsn)
	if err != nil {
		return fail("cannot connect to the pin store to read its standbys")
	}
	defer conn.Close(ctx)
	read, err := check.ReadStore(ctx, conn)
	if err != nil {
		return fail("pin store state: " + err.Error())
	}
	read.Epoch, read.Records, read.RecordErrs = info.Epoch, info.Records, info.RecordErrs
	return check.JudgeStore(read)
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
	// Not NaN, and nothing an int64 cannot hold (8 EiB).
	if v := n * float64(mult); err != nil || !(v >= 0 && v < 1<<63) {
		return 0, fmt.Errorf("want a size such as 0, 512MiB or 1GiB")
	}
	return int64(n * float64(mult)), nil
}
