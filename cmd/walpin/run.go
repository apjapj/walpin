package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/check"
	"github.com/apjapj/walpin/internal/obs"
	"github.com/apjapj/walpin/internal/pg"
	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/pin/postgres"
	"github.com/apjapj/walpin/internal/proxy"
	"github.com/apjapj/walpin/internal/ramp"
	"github.com/apjapj/walpin/internal/runner"
)

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// run is "walpin run": release pins and reap dead proxies until stopped.
func run(args []string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	store := addStoreFlags(fs)
	blue := fs.String("blue", "", "connection string for blue (env WALPIN_BLUE)")
	green := fs.String("green", "", "connection string for green (env WALPIN_GREEN)")
	interval := fs.Duration("interval", time.Second, "time between passes")
	minHold := fs.Duration("min-hold", 0, "minimum time to hold a pin; use the proxies' value")
	blueSlot := fs.String("blue-slot", "from_blue", "slot on blue used by green's subscription")
	greenSlot := fs.String("green-slot", "from_green", "slot on green used by blue's subscription")
	lockTimeout := fs.Duration("lock-timeout", 2*time.Second, "how long a fence waits for a holder's transactions")
	clusterTimeout := fs.Duration("cluster-timeout", pg.DefaultTimeout, "longest one call to a cluster may take, waits for locks apart")
	once := fs.Bool("once", false, "run one pass, then exit with status 1 if it failed")
	metrics := fs.String("metrics-listen", "", "host:port to serve /metrics, /healthz and /readyz on, over plain HTTP; give -metrics-token-file or keep it private")
	metricsToken := fs.String("metrics-token-file", "", "file holding a token that a reader of /metrics must send (Authorization: Bearer TOKEN); /healthz and /readyz stay open")
	drainAfter := fs.Duration("drain-after", 0, "drain a tenant whose pin has stayed this long though the ramp wants it elsewhere; 0 turns draining off")
	drainTimeout := fs.Duration("drain-timeout", 10*time.Second, "longest a drain may hold a tenant's new transactions")
	drainMax := fs.Int("drain-max", 16, "tenants that may drain at once; drained together they stop writing and the other cluster catches up sooner")
	percent := fs.Int("percent", 0, "the proxies' ramp, for draining; use -percent-file if it changes")
	percentFile := fs.String("percent-file", "", "the proxies' ramp file, reread every second; draining only")
	migration := fs.String("migration-id", "default", "the proxies' -migration-id; draining only")
	rampFromStore := fs.Bool("ramp-store", false, "follow the ramp kept in the PostgreSQL pin store (walpin ramp set) instead of -percent or -percent-file")
	pauseErrs := fs.Int("pause-after-errors", 0, "pause the ramp in the store when this many passes in a row failed; 0 never; needs -ramp-store")
	pauseLag := fs.Int64("pause-lag-bytes", 0, "pause the ramp in the store when replication in either direction stays this many bytes behind; 0 never; needs -ramp-store")
	pauseLagFor := fs.Duration("pause-lag-for", 30*time.Second, "how long replication must stay behind -pause-lag-bytes before the ramp is paused")
	fs.Parse(args)
	// Passwords belong in the environment, not in the process list.
	if *blue == "" {
		*blue = os.Getenv("WALPIN_BLUE")
	}
	if *green == "" {
		*green = os.Getenv("WALPIN_GREEN")
	}
	if err := store.check(); err != nil {
		fmt.Fprintln(os.Stderr, "walpin run:", err)
		return 2
	}
	if *blue == "" || *green == "" {
		fmt.Fprintln(os.Stderr, "walpin run: -blue and -green are required (or WALPIN_BLUE, WALPIN_GREEN)")
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	s, err := store.open(ctx, *minHold)
	if err != nil {
		log.Printf("walpin run: %v", err)
		return 1
	}
	defer s.Close()
	logStoreProblem(ctx, s)
	c, err := pg.Open(ctx, pg.Config{
		BlueDSN: *blue, GreenDSN: *green, LockTimeout: *lockTimeout, Timeout: *clusterTimeout,
		Slots: map[pin.Cluster]string{pin.Blue: *blueSlot, pin.Green: *greenSlot},
	})
	if err != nil {
		log.Printf("walpin run: %v", err)
		return 1
	}
	defer c.Close()
	cfg := runner.Config{Store: s, Positions: c, Fencer: c, Recorder: c, Pruner: c, Interval: *interval, Logf: log.Printf}
	stats := runner.NewDrainStats()
	held := &runner.HeldStats{}
	var followed *followedRamp
	var rs rampStore
	if *rampFromStore {
		if rs, err = asRampStore(s); err != nil {
			fmt.Fprintln(os.Stderr, "walpin run:", err)
			return 2
		}
		followed = &followedRamp{}
	} else if *pauseErrs > 0 || *pauseLag > 0 {
		fmt.Fprintln(os.Stderr, "walpin run: -pause-after-errors and -pause-lag-bytes pause the ramp in the store: give -ramp-store")
		return 2
	}
	setPercent := false
	fs.Visit(func(f *flag.Flag) { setPercent = setPercent || f.Name == "percent" })
	if *rampFromStore && (*percentFile != "" || setPercent) {
		fmt.Fprintln(os.Stderr, "walpin run: use -ramp-store or -percent or -percent-file, not two of them")
		return 2
	}
	rmp, err := ramp.New(*percent)
	if err != nil {
		fmt.Fprintln(os.Stderr, "walpin run:", err)
		return 2
	}
	if followed != nil {
		if _, err := followed.load(ctx, rs, rmp); err != nil {
			log.Printf("walpin run: -ramp-store: %v (set one with `walpin ramp set`)", err)
			return 1
		}
		log.Printf("walpin run: ramp from the store: %s (version %d)", rmp.Get().Describe(), followed.version.Load())
		go followed.follow(ctx, rs, rmp, time.Second, "walpin run", nil)
		if *pauseErrs > 0 || *pauseLag > 0 {
			ap := &runner.AutoPause{AfterErrors: *pauseErrs, LagBytes: *pauseLag, For: *pauseLagFor, Logf: log.Printf,
				Pause: func(ctx context.Context, reason string) (bool, error) {
					return rs.RampPause(ctx, true, reason, "runner "+whoami())
				},
				Lag: func(ctx context.Context) (int64, error) {
					var worst int64
					for _, owner := range []pin.Cluster{pin.Blue, pin.Green} {
						at, err := c.CurrentLSN(ctx, owner)
						if err != nil {
							return 0, err
						}
						conf, err := c.Confirmed(ctx, owner)
						if err != nil {
							return 0, err
						}
						if at > conf {
							worst = max(worst, int64(at-conf))
						}
					}
					return worst, nil
				}}
			cfg.AfterPass = ap.Observe
		}
	}
	if *drainAfter > 0 {
		if *percentFile == "" && !setPercent && followed == nil {
			fmt.Fprintln(os.Stderr, "walpin run: -drain-after needs the proxies' ramp: give -ramp-store, -percent or -percent-file, so that only tenants that want to move are drained")
			return 2
		}
		if *percentFile != "" && setPercent {
			fmt.Fprintln(os.Stderr, "walpin run: use -percent or -percent-file, not both")
			return 2
		}
		if *drainTimeout <= 0 {
			fmt.Fprintln(os.Stderr, "walpin run: -drain-timeout must be positive")
			return 2
		}
		if *percentFile != "" {
			if _, err := rmp.Reload(*percentFile); err != nil {
				log.Printf("walpin run: %v", err)
				return 1
			}
			go watchRamp(ctx, rmp, *percentFile)
		}
		cfg.Drain = &runner.DrainConfig{After: *drainAfter, Timeout: *drainTimeout, Max: *drainMax,
			Wants: func(t string) pin.Cluster { return rmp.Preferred(*migration, t) }}
		if followed != nil {
			// A paused ramp moves no busy tenant.
			cfg.Drain.Paused = followed.paused.Load
		}
		cfg.DrainStats = stats
	}
	cfg.HeldStats = held
	if *once {
		r := runner.Pass(ctx, cfg)
		log.Printf("released %d pins, reaped %d records", r.Released, r.Reaped)
		if r.Err != nil {
			log.Printf("error: %v", r.Err)
			return 1
		}
		return 0
	}
	if *metrics != "" {
		token, err := metricsTokenOf(*metricsToken)
		if err != nil {
			log.Printf("walpin run: %v", err)
			return 1
		}
		src := obs.Source{Store: s, Positions: c, Token: token, Extra: func(w io.Writer) {
			writeStoreMetrics(w, s)
			if followed != nil {
				followed.writeMetrics(w)
			}
			stats.WriteMetrics(w)
			fmt.Fprintln(w, "# HELP walpin_runner_held_seconds How long the runner has held every pin and drain back because the pin store's timeline is not recorded yet; 0 if it is not held. Alert when it stays above a few minutes.")
			fmt.Fprintln(w, "# TYPE walpin_runner_held_seconds gauge")
			fmt.Fprintf(w, "walpin_runner_held_seconds %.0f\n", held.Seconds())
		}}
		addr, err := obs.Serve(ctx, *metrics, src.Handler())
		if err != nil {
			log.Printf("walpin run: metrics: %v", err)
			return 1
		}
		log.Printf("metrics on http://%s/metrics", addr)
	}
	log.Printf("walpin %s running; interval %s", versionString(), *interval)
	runner.Run(ctx, cfg)
	return 0
}

// warnUnknown logs overrides that name a tenant the proxy does not serve, which
// is usually a typo.
func warnUnknown(c ramp.Config, tenants map[string]bool) {
	for name := range c.Overrides {
		if !tenants[name] {
			log.Printf("walpin proxy: the ramp file fixes %q, which is not in -tenants", name)
		}
	}
}

// watchRamp rereads the ramp file every second and logs a change. A bad file
// keeps the value it had.
func watchRamp(ctx context.Context, r *ramp.Ramp, path string) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	bad := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		old := *r.Get()
		c, err := r.Reload(path)
		switch {
		case err != nil && err.Error() != bad:
			bad = err.Error()
			log.Printf("walpin run: ramp file not read, still %s: %v", old.Describe(), err)
		case err == nil:
			bad = ""
			if c.Describe() != old.Describe() {
				log.Printf("walpin run: ramp now %s", c.Describe())
			}
		}
	}
}

// initStore is "walpin init": create an empty pin store. It refuses to touch
// an existing one.
func initStore(args []string) int {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	store := addStoreFlags(fs)
	fs.Parse(args)
	if err := store.check(); err != nil {
		fmt.Fprintln(os.Stderr, "walpin init:", err)
		return 2
	}
	if err := store.create(context.Background()); err != nil {
		log.Printf("walpin init: %v", err)
		return 1
	}
	return 0
}

// proxyCmd is "walpin proxy": route tenants' transactions by pin.
func proxyCmd(args []string) int {
	fs := flag.NewFlagSet("proxy", flag.ExitOnError)
	store := addStoreFlags(fs)
	blue := fs.String("blue", "", "connection string for blue (env WALPIN_BLUE)")
	green := fs.String("green", "", "connection string for green (env WALPIN_GREEN)")
	listen := fs.String("listen", "127.0.0.1:6432", "host:port to listen on; other than loopback needs -auth-file and TLS")
	tenants := fs.String("tenants", envOr("WALPIN_TENANTS", ""), "comma-separated tenant names: the databases clients may connect to (env WALPIN_TENANTS)")
	tenantsFile := fs.String("tenants-file", envOr("WALPIN_TENANTS_FILE", ""), "file of tenant names instead of -tenants, one or more per line, # starts a comment; reread on SIGHUP (env WALPIN_TENANTS_FILE)")
	migration := fs.String("migration-id", "default", "seed that spreads tenants over the ramp")
	percent := fs.Int("percent", 0, "share of tenants to send to green, 0 to 100; unpinned tenants only")
	percentFile := fs.String("percent-file", "", "file holding the percentage instead of -percent; reread every -percent-file-reread and on SIGHUP")
	percentReread := fs.Duration("percent-file-reread", time.Second, "how often the proxy rereads -percent-file by itself, so that a missed SIGHUP cannot leave it on an old ramp; 0 rereads on SIGHUP only")
	rampFromStore := fs.Bool("ramp-store", false, "follow the ramp kept in the PostgreSQL pin store (walpin ramp set) instead of -percent or -percent-file; reread every second")
	minHold := fs.Duration("min-hold", 0, "minimum time to hold a pin; the runner must use the same value")
	authFile := fs.String("auth-file", envOr("WALPIN_AUTH_FILE", ""), "users in PgBouncer's auth_file format, reread on SIGHUP (env WALPIN_AUTH_FILE)")
	tlsCert := fs.String("tls-cert-file", "", "server certificate (PEM); with -tls-key-file, makes TLS mandatory")
	tlsKey := fs.String("tls-key-file", "", "server private key (PEM)")
	tlsClientCA := fs.String("tls-client-ca-file", "", "certificate authorities (PEM): every client must present a certificate signed by one of them, as well as logging in; needs -tls-cert-file")
	tenantMax := fs.Int("tenant-max-conns", 0, "most transactions one tenant may have open at once; more wait. 0 is no limit")
	tenantWait := fs.Duration("tenant-max-wait", 30*time.Second, "longest a transaction waits for its tenant's place under -tenant-max-conns before it fails")
	noReads := fs.Bool("no-read-detection", false, "do not ask the cluster after every transaction whether it wrote (PostgreSQL 18 and later): every transaction then counts as a write, so pins last longer, and the cluster is spared one statement per transaction")
	writeWindow := fs.Duration("write-window", time.Second, "PostgreSQL 18 and later: after a tenant is seen to write, count its transactions as writes for this long without asking the cluster (0: ask after every transaction)")
	reportState := fs.Bool("report-session-state", false, "count and log what clients leave on a connection between transactions (temporary tables, session advisory locks, LISTEN, SQL PREPARE, WITH HOLD cursors); one more query after every transaction")
	metrics := fs.String("metrics-listen", "", "host:port to serve /metrics, /healthz and /readyz on, over plain HTTP; give -metrics-token-file or keep it private")
	metricsToken := fs.String("metrics-token-file", "", "file holding a token that a reader of /metrics must send (Authorization: Bearer TOKEN); /healthz and /readyz stay open")
	shutdownTimeout := fs.Duration("shutdown-timeout", 30*time.Second, "on SIGTERM, how long transactions in flight may finish before the proxy exits anyway")
	lease := fs.Duration("lease-ttl", 10*time.Second, "how long a heartbeat keeps this proxy alive; after that the runner reaps it")
	clusterTimeout := fs.Duration("cluster-timeout", pg.DefaultTimeout, "longest opening a connection to a cluster may take, unless its connection string sets connect_timeout, and longest each of the proxy's own questions to a cluster at start may take")
	maxConns := fs.Int("max-conns", 20, "most connections the proxy keeps to each cluster, shared by all clients")
	minConns := fs.Int("min-conns", 0, "connections to each cluster the proxy opens at start and keeps open, so that the first transactions sent to a cluster do not wait for connections to be opened; at most -max-conns")
	storeMinConns := fs.Int("store-min-conns", -1, "connections to a PostgreSQL pin store the proxy opens at start and keeps open, so that the first transactions do not wait for them to be opened; -1: as many as -store-pool allows, 0: open them when first needed")
	maxClients := fs.Int("max-client-conns", 1000, "most client connections admitted at once; more are refused (SQLSTATE 53300)")
	maxPending := fs.Int("max-pending-logins", 0, "most connections negotiating TLS or logging in at once; a login that finds more is refused with an error, logged and counted (0: the same as -max-client-conns)")
	allowIgnored := fs.Bool("allow-ignored-settings", false, "let in clients that ask for connection settings the proxy cannot apply, with a warning, instead of refusing them")
	beginWait := fs.Duration("begin-wait", 5*time.Second, "how long to retry a transaction that cannot start (pin store or cluster briefly unreachable) before the client's session ends; 0 fails at once")
	fs.Parse(args)
	if *blue == "" {
		*blue = os.Getenv("WALPIN_BLUE")
	}
	if *green == "" {
		*green = os.Getenv("WALPIN_GREEN")
	}
	if err := store.check(); err != nil {
		fmt.Fprintln(os.Stderr, "walpin proxy:", err)
		return 2
	}
	if *maxConns < 1 || *maxConns > 10000 {
		fmt.Fprintln(os.Stderr, "walpin proxy: -max-conns must be 1 to 10000")
		return 2
	}
	if *storeMinConns < -1 {
		fmt.Fprintln(os.Stderr, "walpin proxy: -store-min-conns must be -1 or more")
		return 2
	}
	if *minConns < 0 || *minConns > *maxConns {
		fmt.Fprintln(os.Stderr, "walpin proxy: -min-conns must be 0 to -max-conns")
		return 2
	}
	if *maxClients < 1 || *maxClients > 1000000 || *maxPending < 0 || *maxPending > 100000 {
		fmt.Fprintln(os.Stderr, "walpin proxy: -max-client-conns must be 1 to 1000000 and -max-pending-logins 0 to 100000")
		return 2
	}
	if *blue == "" || *green == "" || (*tenants == "" && *tenantsFile == "") || *percent < 0 || *percent > 100 {
		fmt.Fprintln(os.Stderr, "walpin proxy: -blue, -green and -tenants or -tenants-file are required, and -percent must be 0 to 100")
		return 2
	}
	if *tenants != "" && *tenantsFile != "" {
		fmt.Fprintln(os.Stderr, "walpin proxy: use -tenants or -tenants-file, not both")
		return 2
	}
	var names []string
	if *tenantsFile == "" {
		names = strings.Split(*tenants, ",")
	} else {
		var err error
		if names, err = readTenants(*tenantsFile); err != nil {
			log.Printf("walpin proxy: %v", err)
			return 1
		}
	}
	setPercent := false
	fs.Visit(func(f *flag.Flag) { setPercent = setPercent || f.Name == "percent" })
	if (*percentFile != "" && setPercent) || (*rampFromStore && (*percentFile != "" || setPercent)) {
		fmt.Fprintln(os.Stderr, "walpin proxy: use one of -ramp-store, -percent and -percent-file")
		return 2
	}
	rmp, err := ramp.New(*percent)
	if err != nil {
		fmt.Fprintln(os.Stderr, "walpin proxy:", err)
		return 2
	}
	if *percentFile != "" {
		if _, err := rmp.Reload(*percentFile); err != nil {
			log.Printf("walpin proxy: %v", err)
			return 1
		}
	}
	var users []proxy.User
	if *authFile != "" {
		var err error
		if users, err = readUsers(*authFile); err != nil {
			log.Printf("walpin proxy: %v", err)
			return 1
		}
	}
	tlsConf, err := tlsConfig(*tlsCert, *tlsKey, *tlsClientCA)
	if err != nil {
		log.Printf("walpin proxy: TLS: %v", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	starting := newStartup()
	s, err := store.open(ctx, *minHold, postgres.WithMinConns(*storeMinConns))
	starting.done("pin store")
	if err != nil {
		log.Printf("walpin proxy: %v (after %v)", err, starting)
		return 1
	}
	defer s.Close()
	logStoreProblem(ctx, s)
	var followed *followedRamp
	if *rampFromStore {
		rs, err := asRampStore(s)
		if err != nil {
			fmt.Fprintln(os.Stderr, "walpin proxy:", err)
			return 2
		}
		followed = &followedRamp{}
		if _, err := followed.load(ctx, rs, rmp); err != nil {
			log.Printf("walpin proxy: -ramp-store: %v (set one with `walpin ramp set`)", err)
			return 1
		}
		log.Printf("walpin proxy: ramp from the store: %s (version %d)", rmp.Get().Describe(), followed.version.Load())
		go followed.follow(ctx, rs, rmp, time.Second, "walpin proxy", nil)
	}
	c, err := pg.Open(ctx, pg.Config{BlueDSN: *blue, GreenDSN: *green, Timeout: *clusterTimeout})
	starting.done("clusters")
	if err != nil {
		log.Printf("walpin proxy: %v (after %v)", err, starting)
		return 1
	}
	defer c.Close()
	warnRole(ctx, *blue, *green)
	starting.done("role check")
	p, err := proxy.Start(ctx, proxy.Options{
		Store: s, BlueDSN: *blue, GreenDSN: *green, LSN: c, Guard: c, LeaseTTL: *lease, Listen: *listen, Users: users, TLS: tlsConf,
		Tenants:            names,
		Preferred:          func(t string) pin.Cluster { return rmp.Preferred(*migration, t) },
		Logf:               log.Printf,
		Step:               starting.done,
		ReportSessionState: *reportState, NoReadDetection: *noReads, WriteWindow: *writeWindow, TenantMaxConns: *tenantMax, TenantMaxWait: *tenantWait,

		AllowIgnoredSettings: *allowIgnored,
		BeginWait:            *beginWait,
		MaxConns:             int32(*maxConns),
		MinConns:             int32(*minConns),
		ClusterTimeout:       *clusterTimeout,
		MaxClientConns:       int32(*maxClients),
		MaxPendingLogins:     *maxPending,
	})
	if err != nil {
		log.Printf("walpin proxy: %v (after %v)", err, starting)
		return 1
	}
	log.Printf("walpin proxy: started in %v", starting)
	if *metrics != "" {
		ready := func() error {
			select {
			case <-p.Fenced():
				return errors.New("fenced")
			default:
			}
			if ctx.Err() != nil {
				return errors.New("shutting down")
			}
			if p.Draining() {
				return errors.New("draining")
			}
			return nil
		}
		token, err := metricsTokenOf(*metricsToken)
		if err != nil {
			log.Printf("walpin proxy: %v", err)
			p.Close()
			return 1
		}
		src := obs.Source{Store: s, Ready: ready, Token: token, Extra: func(w io.Writer) {
			p.WriteMetrics(w)
			writeStoreMetrics(w, s)
			fmt.Fprintln(w, "# HELP walpin_ramp_percent Share of unpinned tenants sent to green.")
			fmt.Fprintln(w, "# TYPE walpin_ramp_percent gauge")
			fmt.Fprintf(w, "walpin_ramp_percent %d\n", rmp.Percent())
			fmt.Fprintln(w, "# HELP walpin_ramp_overrides Tenants fixed to one cluster by the ramp file.")
			fmt.Fprintln(w, "# TYPE walpin_ramp_overrides gauge")
			fmt.Fprintf(w, "walpin_ramp_overrides %d\n", len(rmp.Get().Overrides))
			if followed != nil {
				followed.writeMetrics(w)
			}
		}}
		// Not ctx: /readyz must still answer, with "no", while transactions
		// finish after a signal.
		serving, done := context.WithCancel(context.Background())
		defer done()
		addr, err := obs.Serve(serving, *metrics, src.Handler())
		if err != nil {
			log.Printf("walpin proxy: metrics: %v", err)
			p.Close()
			return 1
		}
		log.Printf("metrics on http://%s/metrics", addr)
	}
	log.Printf("walpin %s proxy listening on %s, %s", versionString(), p.Addr(), rmp.Get().Describe())
	tenantSet := map[string]bool{}
	for _, tn := range names {
		tenantSet[tn] = true
	}
	warnUnknown(*rmp.Get(), tenantSet)
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	// reloadRamp reads the ramp file again. From the timer it is quiet unless
	// the ramp changed or the error is a new one; SIGHUP always answers.
	badRamp := ""
	reloadRamp := func(asked bool) {
		old := *rmp.Get()
		n, err := rmp.Reload(*percentFile)
		switch {
		case err != nil:
			if asked || err.Error() != badRamp {
				log.Printf("walpin proxy: ramp not changed, still %s: %v", old.Describe(), err)
			}
			badRamp = err.Error()
		case asked || n.Describe() != old.Describe():
			badRamp = ""
			log.Printf("walpin proxy: ramp %d%% -> %d%% of unpinned tenants to green (%s)", old.Percent, n.Percent, n.Describe())
			warnUnknown(n, tenantSet)
		default:
			badRamp = ""
		}
	}
	var reread <-chan time.Time
	if *percentFile != "" && *percentReread > 0 {
		t := time.NewTicker(*percentReread)
		defer t.Stop()
		reread = t.C
	}
	// SIGUSR1 drains: no new logins, and the proxy stops by itself when the last
	// client has left. empty counts the seconds in a row without a client, so
	// that a login between the check and the count is not cut off.
	usr1 := make(chan os.Signal, 1)
	signal.Notify(usr1, syscall.SIGUSR1)
	defer signal.Stop(usr1)
	var drainTick <-chan time.Time
	empty, lastBusy := 0, -1
	refused := false
	for {
		select {
		case <-reread:
			reloadRamp(false)
			continue
		case <-usr1:
			if !p.Draining() {
				p.Drain()
				t := time.NewTicker(time.Second)
				defer t.Stop()
				drainTick = t.C
				log.Printf("walpin proxy: draining: new logins are refused; %d clients are logged in; the proxy stops when the last one has left (SIGTERM stops it now)", p.Busy())
			}
			continue
		case <-drainTick:
			n := p.Busy()
			if n > 0 {
				if n != lastBusy {
					log.Printf("walpin proxy: draining: %d clients left", n)
				}
				empty, lastBusy = 0, n
				continue
			}
			if empty++; empty < 2 {
				continue
			}
			log.Printf("walpin proxy: draining: the last client has left")
			stop()
		case <-hup:
			if *tenantsFile != "" || *authFile != "" {
				if names, err := reload(p, *tenantsFile, *authFile); err != nil {
					log.Printf("walpin proxy: tenants and users not changed: %v", err)
				} else {
					if names != nil {
						tenantSet = map[string]bool{}
						for _, tn := range names {
							tenantSet[tn] = true
						}
					}
				}
			}
			if *percentFile == "" {
				if *authFile == "" && *tenantsFile == "" {
					log.Printf("walpin proxy: SIGHUP ignored: no -percent-file, -tenants-file or -auth-file")
				}
				continue
			}
			reloadRamp(true)
			continue
		case <-ctx.Done():
		case <-p.Fenced():
			// Cancelling the context drains the sessions, as a signal does;
			// closing alone would wait for idle clients to leave.
			refused = true
			stop()
		}
		break
	}
	// The signal also told every session to finish its transaction and close, and
	// the listener has stopped. Wait for that, but not for ever.
	log.Printf("walpin proxy: shutting down; letting transactions in flight finish (up to %s)", *shutdownTimeout)
	closed := make(chan struct{})
	go func() { p.Close(); close(closed) }()
	select {
	case <-closed:
		log.Printf("walpin proxy: stopped")
		if refused {
			return 1
		}
		return 0
	case <-time.After(*shutdownTimeout):
		log.Printf("walpin proxy: transactions still running after %s, exiting anyway; the runner reaps them once the lease expires", *shutdownTimeout)
		return 1
	}
}

// metricsTokenOf reads -metrics-token-file; no file is no token.
func metricsTokenOf(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	t, err := obs.ReadToken(path)
	if err != nil {
		return "", fmt.Errorf("-metrics-token-file: %w", err)
	}
	return t, nil
}

func readUsers(path string) ([]proxy.User, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return proxy.ParseAuthFile(f)
}

// reload rereads the tenants and users files, whichever are given, and applies
// both or neither. It returns the new tenant names, or nil without a file. A bad
// or empty file changes nothing.
func reload(p *proxy.Proxy, tenantsFile, authFile string) (names []string, err error) {
	if tenantsFile != "" {
		if names, err = readTenants(tenantsFile); err != nil {
			return nil, err
		}
	}
	var users []proxy.User
	if authFile != "" {
		if users, err = readUsers(authFile); err != nil {
			return nil, err
		}
		if len(users) == 0 {
			return nil, errors.New("proxy: no users")
		}
	}
	if err := p.Reload(names, users); err != nil {
		return nil, err
	}
	if names != nil {
		log.Printf("walpin proxy: tenants reloaded: %d", len(names))
	}
	if users != nil {
		log.Printf("walpin proxy: users reloaded: %d", len(users))
	}
	return names, nil
}

// warnRole logs a warning for each cluster where clients, whose SQL runs as the
// proxy's role, could interfere with the guard. It does not stop the proxy.
func warnRole(ctx context.Context, blue, green string) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, c := range []struct {
		cl  pin.Cluster
		dsn string
	}{{pin.Blue, blue}, {pin.Green, green}} {
		conn, err := pgx.Connect(ctx, c.dsn)
		if err != nil {
			// The message may echo parts of the connection string.
			log.Printf("walpin proxy: warning: %s: cannot connect to check the proxy's role", c.cl)
			continue
		}
		var role string
		if err := conn.QueryRow(ctx, "SELECT session_user").Scan(&role); err != nil {
			log.Printf("walpin proxy: warning: %s: cannot check the proxy's role: %v", c.cl, err)
		} else {
			for _, r := range check.ProxyRole(ctx, c.cl, conn, role) {
				if r.Level != check.OK {
					log.Printf("walpin proxy: warning: %s: %s; clients could defeat the guard, see deploy/sql/roles.sql", c.cl, r.Message)
				}
			}
		}
		conn.Close(ctx)
	}
}

// logStoreProblem logs, once at start, a session or slot that already keeps the
// pin store's vacuum from working. Only the PostgreSQL store can tell.
func logStoreProblem(ctx context.Context, s pinStore) {
	h, ok := s.(interface {
		StartupProblem(context.Context) string
	})
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if p := h.StartupProblem(ctx); p != "" {
		log.Print("pin store, at start: ", p)
	}
}
