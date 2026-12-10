package main

import (
	"context"
	"crypto/tls"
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
	once := fs.Bool("once", false, "run one pass, then exit with status 1 if it failed")
	metrics := fs.String("metrics-listen", "", "host:port to serve /metrics, /healthz and /readyz on; no authentication, so keep it private")
	drainAfter := fs.Duration("drain-after", 0, "drain a tenant whose pin has stayed this long though the ramp wants it elsewhere; 0 turns draining off")
	drainTimeout := fs.Duration("drain-timeout", 10*time.Second, "longest a drain may hold a tenant's new transactions")
	drainMax := fs.Int("drain-max", 1, "tenants that may drain at once")
	percent := fs.Int("percent", 0, "the proxies' ramp, for draining; use -percent-file if it changes")
	percentFile := fs.String("percent-file", "", "the proxies' ramp file, reread every second; draining only")
	migration := fs.String("migration-id", "default", "the proxies' -migration-id; draining only")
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
	c, err := pg.Open(ctx, pg.Config{
		BlueDSN: *blue, GreenDSN: *green, LockTimeout: *lockTimeout,
		Slots: map[pin.Cluster]string{pin.Blue: *blueSlot, pin.Green: *greenSlot},
	})
	if err != nil {
		log.Printf("walpin run: %v", err)
		return 1
	}
	defer c.Close()
	cfg := runner.Config{Store: s, Positions: c, Fencer: c, Recorder: c, Pruner: c, Interval: *interval, Logf: log.Printf}
	stats := &runner.DrainStats{}
	if *drainAfter > 0 {
		setPercent := false
		fs.Visit(func(f *flag.Flag) { setPercent = setPercent || f.Name == "percent" })
		if *percentFile == "" && !setPercent {
			fmt.Fprintln(os.Stderr, "walpin run: -drain-after needs the proxies' ramp: give -percent or -percent-file, so that only tenants that want to move are drained")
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
		rmp, err := ramp.New(*percent)
		if err != nil {
			fmt.Fprintln(os.Stderr, "walpin run:", err)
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
		cfg.DrainStats = stats
	}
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
		src := obs.Source{Store: s, Positions: c, Extra: func(w io.Writer) {
			fmt.Fprintln(w, "# HELP walpin_runner_drains_total Automatic drains of busy tenants, by outcome.")
			fmt.Fprintln(w, "# TYPE walpin_runner_drains_total counter")
			fmt.Fprintf(w, "walpin_runner_drains_total{outcome=\"started\"} %d\n", stats.Started.Load())
			fmt.Fprintf(w, "walpin_runner_drains_total{outcome=\"done\"} %d\n", stats.Done.Load())
			fmt.Fprintf(w, "walpin_runner_drains_total{outcome=\"failed\"} %d\n", stats.Failed.Load())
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
	migration := fs.String("migration-id", "default", "seed that spreads tenants over the ramp")
	percent := fs.Int("percent", 0, "share of tenants to send to green, 0 to 100; unpinned tenants only")
	percentFile := fs.String("percent-file", "", "file holding the percentage instead of -percent; the proxy rereads it on SIGHUP")
	minHold := fs.Duration("min-hold", 0, "minimum time to hold a pin; the runner must use the same value")
	authFile := fs.String("auth-file", envOr("WALPIN_AUTH_FILE", ""), "users in PgBouncer's auth_file format, reread on SIGHUP (env WALPIN_AUTH_FILE)")
	tlsCert := fs.String("tls-cert-file", "", "server certificate (PEM); with -tls-key-file, makes TLS mandatory")
	tlsKey := fs.String("tls-key-file", "", "server private key (PEM)")
	metrics := fs.String("metrics-listen", "", "host:port to serve /metrics, /healthz and /readyz on; no authentication, so keep it private")
	shutdownTimeout := fs.Duration("shutdown-timeout", 30*time.Second, "on SIGTERM, how long transactions in flight may finish before the proxy exits anyway")
	lease := fs.Duration("lease-ttl", 10*time.Second, "how long a heartbeat keeps this proxy alive; after that the runner reaps it")
	maxConns := fs.Int("max-conns", 20, "most connections the proxy keeps to each cluster, shared by all clients")
	allowIgnored := fs.Bool("allow-ignored-settings", false, "let in clients that ask for connection settings the proxy cannot apply, with a warning, instead of refusing them")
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
	if *blue == "" || *green == "" || *tenants == "" || *percent < 0 || *percent > 100 {
		fmt.Fprintln(os.Stderr, "walpin proxy: -blue, -green and -tenants are required, and -percent must be 0 to 100")
		return 2
	}
	setPercent := false
	fs.Visit(func(f *flag.Flag) { setPercent = setPercent || f.Name == "percent" })
	if *percentFile != "" && setPercent {
		fmt.Fprintln(os.Stderr, "walpin proxy: use -percent or -percent-file, not both")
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
	var tlsConf *tls.Config
	if *tlsCert != "" || *tlsKey != "" {
		pair, err := tls.LoadX509KeyPair(*tlsCert, *tlsKey)
		if err != nil {
			log.Printf("walpin proxy: TLS: %v", err)
			return 1
		}
		tlsConf = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	s, err := store.open(ctx, *minHold)
	if err != nil {
		log.Printf("walpin proxy: %v", err)
		return 1
	}
	defer s.Close()
	c, err := pg.Open(ctx, pg.Config{BlueDSN: *blue, GreenDSN: *green})
	if err != nil {
		log.Printf("walpin proxy: %v", err)
		return 1
	}
	defer c.Close()
	warnRole(ctx, *blue, *green)
	p, err := proxy.Start(ctx, proxy.Options{
		Store: s, BlueDSN: *blue, GreenDSN: *green, LSN: c, Guard: c, LeaseTTL: *lease, Listen: *listen, Users: users, TLS: tlsConf,
		Tenants:   strings.Split(*tenants, ","),
		Preferred: func(t string) pin.Cluster { return rmp.Preferred(*migration, t) },
		Logf:      log.Printf,

		AllowIgnoredSettings: *allowIgnored,
		MaxConns:             int32(*maxConns),
	})
	if err != nil {
		log.Printf("walpin proxy: %v", err)
		return 1
	}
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
			return nil
		}
		src := obs.Source{Store: s, Ready: ready, Extra: func(w io.Writer) {
			p.WriteMetrics(w)
			fmt.Fprintln(w, "# HELP walpin_ramp_percent Share of unpinned tenants sent to green.")
			fmt.Fprintln(w, "# TYPE walpin_ramp_percent gauge")
			fmt.Fprintf(w, "walpin_ramp_percent %d\n", rmp.Percent())
			fmt.Fprintln(w, "# HELP walpin_ramp_overrides Tenants fixed to one cluster by the ramp file.")
			fmt.Fprintln(w, "# TYPE walpin_ramp_overrides gauge")
			fmt.Fprintf(w, "walpin_ramp_overrides %d\n", len(rmp.Get().Overrides))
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
	for _, tn := range strings.Split(*tenants, ",") {
		tenantSet[tn] = true
	}
	warnUnknown(*rmp.Get(), tenantSet)
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	refused := false
	for {
		select {
		case <-hup:
			if *authFile != "" {
				if n, err := reloadUsers(p, *authFile); err != nil {
					log.Printf("walpin proxy: users not changed: %v", err)
				} else {
					log.Printf("walpin proxy: users reloaded: %d", n)
				}
			}
			if *percentFile == "" {
				if *authFile == "" {
					log.Printf("walpin proxy: SIGHUP ignored: no -percent-file or -auth-file")
				}
				continue
			}
			old := *rmp.Get()
			n, err := rmp.Reload(*percentFile)
			switch {
			case err != nil:
				log.Printf("walpin proxy: ramp not changed, still %s: %v", old.Describe(), err)
			default:
				log.Printf("walpin proxy: ramp %d%% -> %d%% of unpinned tenants to green (%s)", old.Percent, n.Percent, n.Describe())
				warnUnknown(n, tenantSet)
			}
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

func readUsers(path string) ([]proxy.User, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return proxy.ParseAuthFile(f)
}

// reloadUsers rereads the auth file. A bad or empty file changes nothing.
func reloadUsers(p *proxy.Proxy, path string) (int, error) {
	users, err := readUsers(path)
	if err != nil {
		return 0, err
	}
	return len(users), p.SetUsers(users)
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
