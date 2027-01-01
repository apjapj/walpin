package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DataDog/pg-proxy/pkg/auth"
	pgbackend "github.com/DataDog/pg-proxy/pkg/backend"
	"github.com/DataDog/pg-proxy/pkg/limiter"
	"github.com/DataDog/pg-proxy/pkg/listener"
	"github.com/DataDog/pg-proxy/pkg/pool"
	"github.com/DataDog/pg-proxy/pkg/protocol"
	"github.com/DataDog/pg-proxy/pkg/server"
	"github.com/DataDog/pg-proxy/pkg/session"
	"github.com/DataDog/pg-proxy/pkg/topology"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/apjapj/walpin/internal/pin"
)

// Options start a proxy.
type Options struct {
	Store pin.Store
	// BlueDSN and GreenDSN reach the clusters. The role in them is the one the
	// proxy runs transactions as, and the one clients must connect as.
	BlueDSN, GreenDSN string
	LSN               LSNSource
	// Guard registers the proxy's holder on both clusters at start.
	Guard Registrar
	// LeaseTTL is how long a heartbeat keeps this proxy alive in the store; it
	// is renewed three times as often. Default 10s. If the proxy stops, the
	// runner reaps it once the lease has run out.
	LeaseTTL time.Duration
	// Listen is host:port. Without Users it must be loopback, and any client
	// that connects as the proxy's own role is let in. A non-loopback address
	// needs Users and TLS.
	Listen string
	// Users enables SCRAM-SHA-256 login. A user may connect to every tenant
	// unless its Tenants say otherwise.
	Users []User
	// TLS, if set, makes TLS mandatory for clients.
	TLS       *tls.Config
	Tenants   []string
	Preferred func(tenant string) pin.Cluster
	Logf      func(format string, args ...any)
	// MaxClientConns is the most client connections admitted at once; more are
	// refused with SQLSTATE 53300. Default 1000.
	MaxClientConns int32
	// MaxPendingLogins bounds connections still negotiating TLS or logging in;
	// a login that finds more is refused with an error message, logged and
	// counted. Beyond ten times as many (at least 1000) connections are closed
	// without a word. Default: MaxClientConns.
	MaxPendingLogins int
	// MaxConns per cluster. Default 20.
	MaxConns int32
	// MinConns per cluster: opened in the background at start and kept open.
	// Default 0: a connection is opened when a transaction first needs one.
	MinConns int32
	// AllowIgnoredSettings lets in a client whose login settings will not take
	// effect, with a warning, instead of refusing it.
	AllowIgnoredSettings bool
	// BeginWait is how long a transaction that cannot start is retried before
	// the client's session ends. Zero fails at once.
	BeginWait time.Duration
	// ReportSessionState, TenantMaxConns, TenantMaxWait: see Config.
	ReportSessionState bool
	// NoReadDetection and WriteWindow: see Config.
	NoReadDetection bool
	WriteWindow     time.Duration
	TenantMaxConns  int
	TenantMaxWait   time.Duration
	// ClusterTimeout is the longest opening a connection to a cluster may take,
	// unless its connection string sets connect_timeout, and the longest each of
	// the proxy's own questions to a cluster at start may take. Default 5s.
	ClusterTimeout time.Duration
	// Step, if set, is called as each part of starting ends, to time it.
	Step func(name string)
}

// Registrar records a holder on both clusters.
type Registrar interface {
	Register(ctx context.Context, holder pin.HolderID) error
}

// Proxy is a running proxy.
type Proxy struct {
	inv    *Inventory
	logins *logins // nil without users
	// failedLocal counts logins refused without users: a client that is not
	// the proxy's own role. loggedLocal keeps that to one log line per user.
	failedLocal atomic.Uint64
	loggedLocal onceLog
	// draining is set by Drain: no new logins; clients already in stay.
	draining     atomic.Bool
	drainRefused atomic.Uint64
	fenced       chan struct{}
	stopBeat     context.CancelFunc
	server       *server.Server
	sessions     *registry
	pending      *loginGate
	backends     []*pgbackend.Runtime
	done         chan error
	once         sync.Once
	refusal      sync.Once
}

// refuse marks the proxy as refused for good and says why, once.
func (p *Proxy) refuse(logf func(string, ...any), why string) {
	p.refusal.Do(func() {
		if logf != nil {
			logf("%s: it is refused from now on; shutting down", why)
		}
		close(p.fenced)
	})
}

// Start opens both clusters, binds the listener and serves in the background.
func Start(ctx context.Context, o Options) (*Proxy, error) {
	if err := checkListen(o.Listen, len(o.Users) > 0, o.TLS != nil); err != nil {
		return nil, err
	}
	if o.MaxConns <= 0 {
		o.MaxConns = 20
	}
	if o.MaxClientConns <= 0 {
		o.MaxClientConns = 1000
	}
	if o.MaxPendingLogins <= 0 {
		o.MaxPendingLogins = int(o.MaxClientConns)
	}
	if o.Guard == nil {
		return nil, errors.New("proxy: Guard is required")
	}
	if o.LeaseTTL <= 0 {
		o.LeaseTTL = 10 * time.Second
	}
	if o.ClusterTimeout <= 0 {
		o.ClusterTimeout = 5 * time.Second
	}
	// A cluster that accepts a connection and then says nothing must not hold
	// the start for ever: ctx has no deadline of its own.
	ask := func() (context.Context, context.CancelFunc) { return context.WithTimeout(ctx, o.ClusterTimeout) }
	p := &Proxy{sessions: newRegistry(), done: make(chan error, 1), fenced: make(chan struct{})}
	fail := func(err error) (*Proxy, error) { p.closeBackends(); return nil, err }
	p.stopBeat = func() {}
	step := o.Step
	if step == nil {
		step = func(string) {}
	}

	var user string
	var statuses map[string]string
	rt := map[pin.Cluster]*pgbackend.Runtime{}
	reenter := map[pin.Cluster]bool{}
	for _, c := range []struct {
		name pin.Cluster
		dsn  string
	}{{pin.Blue, o.BlueDSN}, {pin.Green, o.GreenDSN}} {
		cfg, err := pgxpool.ParseConfig(c.dsn)
		if err != nil {
			return fail(fmt.Errorf("%s: invalid connection string", c.name))
		}
		cfg.MaxConns = o.MaxConns
		cfg.MinConns = min(o.MinConns, o.MaxConns)
		// Without a limit a transaction that needs a new connection waits for
		// as long as its client does. The driver's own limit does not cover
		// the name look-up.
		if cfg.ConnConfig.ConnectTimeout == 0 {
			cfg.ConnConfig.ConnectTimeout = o.ClusterTimeout
		}
		limit, lookup := cfg.ConnConfig.ConnectTimeout, cfg.ConnConfig.LookupFunc
		cfg.ConnConfig.LookupFunc = func(ctx context.Context, host string) ([]string, error) {
			ctx, cancel := context.WithTimeout(ctx, limit)
			defer cancel()
			return lookup(ctx, host)
		}
		pg, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			return fail(fmt.Errorf("%s: could not create pool", c.name))
		}
		if _, ok := o.Store.(pin.Epochal); ok {
			var have bool
			// The simple protocol, here and below: the extended one would leave
			// a prepared statement on a connection that clients are given later.
			qctx, cancel := ask()
			err := pg.QueryRow(qctx, "SELECT to_regprocedure('walpin.enter(text,text,integer)') IS NOT NULL"+
				" AND coalesce(has_table_privilege(to_regclass('walpin.store'), 'SELECT'), false)", pgx.QueryExecModeSimpleProtocol).Scan(&have)
			cancel()
			if err == nil && !have {
				err = errors.New("run deploy/sql/guard.sql and its grants again: this version needs a newer one")
			}
			if err != nil {
				pg.Close()
				return fail(fmt.Errorf("%s: %w", c.name, err))
			}
		}
		// An older guard has no walpin.reenter: the proxy then calls walpin.enter
		// for every transaction, as before 0.47.0.
		var again bool
		qctx, cancel := ask()
		err = pg.QueryRow(qctx, "SELECT to_regprocedure('walpin.reenter(text)') IS NOT NULL"+
			" AND to_regprocedure('walpin.reenter(text,text,integer)') IS NOT NULL", pgx.QueryExecModeSimpleProtocol).Scan(&again)
		cancel()
		if err != nil {
			// Not an old guard: the cluster did not answer.
			pg.Close()
			return fail(fmt.Errorf("connect to %s: %w", c.name, err))
		}
		reenter[c.name] = again
		if !again && o.Logf != nil {
			o.Logf("walpin proxy: the guard on %s has no walpin.reenter, so every transaction looks up its backend's record, which is slow with many connections: run deploy/sql/guard.sql there and restart this proxy", c.name)
		}
		opened := pool.NewPGXPool(pg, pool.PGXHooks{})
		st, err := pgbackend.RetrieveParameterStatuses(opened, string(c.name))
		if err != nil {
			opened.Close()
			return fail(fmt.Errorf("connect to %s: %w", c.name, err))
		}
		r := pgbackend.New(pgbackend.Config{
			ClusterName: string(c.name), PrimaryDatabaseName: cfg.ConnConfig.Database,
			Primary: opened, ParameterStatuses: st,
		})
		rt[c.name] = r
		p.backends = append(p.backends, r)
		if c.name == pin.Blue {
			user, statuses = cfg.ConnConfig.User, st
		}
	}
	inv, err := New(Config{
		Store: o.Store, Blue: rt[pin.Blue], Green: rt[pin.Green], Statuses: statuses,
		LSN: o.LSN, Tenants: o.Tenants, Preferred: o.Preferred, Logf: o.Logf,
		Holder: o.Store.Holder(), BeginWait: o.BeginWait, ReportSessionState: o.ReportSessionState, NoReadDetection: o.NoReadDetection, Reenter: reenter, ClusterTimeout: o.ClusterTimeout, WriteWindow: o.WriteWindow, TenantMaxConns: o.TenantMaxConns, TenantMaxWait: o.TenantMaxWait,
		// A cluster can refuse a proxy that the store still accepts, for
		// example when two stores disagree. It cannot recover by itself.
		Refused: func(c pin.Cluster) {
			p.refuse(o.Logf, fmt.Sprintf("%s says this proxy is fenced or not registered", c))
		},
		// The proxy may hold other connections to the old server, so it stops.
		Stale: func(c pin.Cluster) {
			p.refuse(o.Logf, fmt.Sprintf("%s has seen a newer pin store than the one this proxy reached", c))
		},
	})
	if err != nil {
		return fail(err)
	}
	p.inv = inv
	step("cluster pools")
	// Register before the first heartbeat and before any client can connect.
	if err := o.Guard.Register(ctx, o.Store.Holder()); err != nil {
		return fail(err)
	}
	step("register")
	if err := o.Store.Heartbeat(ctx, o.LeaseTTL); err != nil {
		return fail(fmt.Errorf("first heartbeat: %w", err))
	}
	step("first heartbeat")
	// With users, SCRAM against them; without, only the proxy's own role, which
	// checkListen allows on loopback alone.
	p.loggedLocal.limit = 100
	login := localUser(user, func(asked string) {
		p.failedLocal.Add(1)
		if o.Logf != nil && p.loggedLocal.first(asked) {
			o.Logf("login as user %.64q refused: without an auth file a client must log in as %q, the user the proxy connects to the clusters with (logged once per user)", asked, user)
		}
	})
	if len(o.Users) > 0 {
		if p.logins, err = newLogins(o.Users, o.Tenants, o.Logf); err != nil {
			return fail(err)
		}
		login = p.logins.login
	}
	p.pending = &loginGate{limit: o.MaxPendingLogins, sessions: p.sessions.count, logf: o.Logf}
	srv, err := server.NewServer(ctx, server.Config{
		ListenAddress:              o.Listen,
		AuthenticationMessageLimit: 16 << 10,
		StartupTimeout:             10 * time.Second,
		MaxPendingConnections:      max(10*o.MaxPendingLogins, 1000), // the library's own limit closes silently: a backstop against a flood only
		LoadShedder:                p.pending,
		Admission:                  admission{Admission: limiter.New(limiter.Params{GlobalLimit: o.MaxClientConns, DefaultServiceMax: o.MaxClientConns}), inv: inv},
		Authenticate:               inv.checkSettings(p.gate(login), o.AllowIgnoredSettings),
		TLSConfig:                  o.TLS,
		RequireTLS:                 o.TLS != nil,
		Sessions:                   p.sessions,
		Runtime: server.RuntimeConfig{
			Inventory: inv,
			Settings:  topology.RuntimeConfig{PostgresMessageBufferSize: topology.DefaultPostgresMessageBufferSize},
		},
	})
	if err != nil {
		return fail(err)
	}
	p.server = srv
	beat, stop := context.WithCancel(context.Background())
	p.stopBeat = stop
	go p.heartbeat(beat, o)
	go func() { p.done <- srv.Run() }()
	step("listener")
	return p, nil
}

// heartbeat keeps the lease alive. A condemned holder is refused for good, so
// the proxy reports it and the caller should shut down.
func (p *Proxy) heartbeat(ctx context.Context, o Options) {
	logf := o.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	t := time.NewTicker(o.LeaseTTL / 3)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		hctx, cancel := context.WithTimeout(ctx, o.LeaseTTL/3)
		err := o.Store.Heartbeat(hctx, o.LeaseTTL)
		cancel()
		switch {
		case errors.Is(err, pin.ErrFenced):
			p.refuse(o.Logf, "the pin store has fenced this proxy")
			return
		case err != nil && ctx.Err() == nil:
			logf("heartbeat failed: %v", err)
		}
	}
}

// WriteMetrics writes the proxy's counters in the Prometheus text format.
func (p *Proxy) WriteMetrics(w io.Writer) {
	p.inv.WriteMetrics(w)
	if p.logins != nil {
		fmt.Fprintln(w, "# HELP walpin_proxy_denied_logins_total Logins refused because the user may not use the tenant it asked for.")
		fmt.Fprintln(w, "# TYPE walpin_proxy_denied_logins_total counter")
		fmt.Fprintf(w, "walpin_proxy_denied_logins_total %d\n", p.logins.denied.Load())
	}
	failed := p.failedLocal.Load()
	if p.logins != nil {
		failed += p.logins.failed.Load()
	}
	fmt.Fprintln(w, "# HELP walpin_proxy_failed_logins_total Logins that failed the user check: unknown user or wrong password, or without an auth file a user other than the proxy's own.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_failed_logins_total counter")
	fmt.Fprintf(w, "walpin_proxy_failed_logins_total %d\n", failed)
	draining := 0
	if p.draining.Load() {
		draining = 1
	}
	fmt.Fprintln(w, "# HELP walpin_proxy_pending_refused_logins_total Logins refused because more than -max-pending-logins connections were logging in at once.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_pending_refused_logins_total counter")
	fmt.Fprintf(w, "walpin_proxy_pending_refused_logins_total %d\n", p.pending.refused.Load())
	fmt.Fprintln(w, "# HELP walpin_proxy_draining 1 while the proxy drains: it refuses new logins and stops when the last client has left.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_draining gauge")
	fmt.Fprintf(w, "walpin_proxy_draining %d\n", draining)
	fmt.Fprintln(w, "# HELP walpin_proxy_drain_refused_logins_total Logins refused because the proxy was draining.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_drain_refused_logins_total counter")
	fmt.Fprintf(w, "walpin_proxy_drain_refused_logins_total %d\n", p.drainRefused.Load())
}

// gate refuses every login while the proxy drains, and a login that finds too
// many others in progress, and says so to the client.
func (p *Proxy) gate(login authFunc) authFunc {
	return func(ctx context.Context, r listener.StartupRequest, res listener.StartupResult[server.ResolvedStartup], ex protocol.Exchange) (listener.AuthenticationResult, error) {
		if !p.draining.Load() {
			if p.pending.over() {
				p.pending.refuse()
				// 53300 is too_many_connections: clients and pools retry it.
				_ = ex.Send(&pgproto3.ErrorResponse{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "53300",
					Message: fmt.Sprintf("too many connections are logging in to this walpin proxy at once (more than %d)", p.pending.limit),
					Hint:    "Try again. The proxy's -max-pending-logins sets the limit."})
				return listener.AuthenticationResult{}, listener.ErrAuthenticationFailed
			}
			return login(ctx, r, res, ex)
		}
		p.drainRefused.Add(1)
		// 57P03 is cannot_connect_now, what PostgreSQL answers while it shuts down.
		_ = ex.Send(&pgproto3.ErrorResponse{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "57P03",
			Message: "this walpin proxy is draining and takes no new connections",
			Hint:    "Connect to the database directly, or to a proxy that is not draining."})
		return listener.AuthenticationResult{}, listener.ErrAuthenticationFailed
	}
}

// Drain makes the proxy refuse new logins from now on. Clients already logged in
// keep working until they leave; Busy says how many are left. It cannot be undone.
func (p *Proxy) Drain() { p.draining.Store(true) }

// Draining says whether Drain was called.
func (p *Proxy) Draining() bool { return p.draining.Load() }

// Busy is the number of clients logged in, plus logins that passed the check and
// are not yet counted as clients.
func (p *Proxy) Busy() int {
	p.inv.pendingMu.Lock()
	n := len(p.inv.pending)
	p.inv.pendingMu.Unlock()
	return n + int(p.inv.stats.clients.Load())
}

// Fenced is closed if the pin store condemned this proxy or a cluster refused it.
// The caller should stop it and start a new one.
func (p *Proxy) Fenced() <-chan struct{} { return p.fenced }

// Addr is the address clients connect to.
func (p *Proxy) Addr() net.Addr { return p.server.Addr() }

// Close stops accepting connections, waits for sessions to end, and closes the
// pools. Close the pin store afterwards.
func (p *Proxy) Close() error {
	var err error
	p.once.Do(func() {
		p.stopBeat()
		err = p.server.Close()
		p.sessions.Wait()
		p.inv.Close()
		p.closeBackends()
	})
	return err
}

func (p *Proxy) closeBackends() {
	for _, b := range p.backends {
		b.Close()
	}
}

// checkListen refuses a listener that would accept unauthenticated or
// unencrypted clients from the network.
func checkListen(listen string, authenticated, tlsOn bool) error {
	ap, err := netip.ParseAddrPort(listen)
	if err != nil {
		return errors.New("proxy: listen address must be an IP address and port")
	}
	if ap.Addr().IsLoopback() {
		return nil
	}
	switch {
	case !authenticated:
		return errors.New("proxy: a listen address other than loopback needs an auth file")
	case !tlsOn:
		return errors.New("proxy: a listen address other than loopback needs TLS")
	}
	return nil
}

type authFunc = func(context.Context, listener.StartupRequest, listener.StartupResult[server.ResolvedStartup], protocol.Exchange) (listener.AuthenticationResult, error)

// checkSettings refuses, after a successful login, a client that asked for
// settings it would not get. The library's own errors are generic, so the
// reason is sent to the client first.
func (i *Inventory) checkSettings(login authFunc, allow bool) authFunc {
	return func(ctx context.Context, r listener.StartupRequest, res listener.StartupResult[server.ResolvedStartup], ex protocol.Exchange) (listener.AuthenticationResult, error) {
		auth, err := login(ctx, r, res, ex)
		if err != nil {
			return auth, err
		}
		refused, differs, apply := startupProblems(r.Parameters, i.cfg.Statuses)
		tenant := res.LogicalDatabase
		for _, name := range differs {
			i.ignored(atLogin, tenant, name, "differs from the server's, which applies")
		}
		if allow {
			for _, name := range refused {
				i.ignored(atLogin, tenant, name, "was sent at login and is not applied")
			}
		} else if len(refused) > 0 {
			return i.refuseLogin(ex, tenant, refused)
		}
		auth.Service = i.newState(auth.Service, apply)
		return auth, nil
	}
}

// refuseLogin tells the client which settings keep it out, then ends the login.
func (i *Inventory) refuseLogin(ex protocol.Exchange, tenant string, refused []string) (listener.AuthenticationResult, error) {
	auth := listener.AuthenticationResult{}
	i.stats.refusedLogins.Add(1)
	why := "walpin cannot apply these connection settings: " + quoteNames(refused)
	if i.atLoginLog.first("refused\x00" + tenant + "\x00" + why) {
		i.cfg.Logf("tenant %.64q: login refused: %s (logged once)", tenant, why)
	}
	if err := ex.Send(&pgproto3.ErrorResponse{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "0A000",
		Message: why, Hint: "Remove them, or start the proxy with -allow-ignored-settings. search_path, statement_timeout, lock_timeout, idle_in_transaction_session_timeout, application_name and default_transaction_* are applied when they have a valid value."}); err != nil {
		return auth, err
	}
	return auth, listener.ErrAuthenticationFailed
}

// logins holds the users that may log in, replaceable while the proxy runs.
type logins struct {
	// mu orders reloads. tenants and users are what the current set was built
	// from; only set reads or writes them.
	mu      sync.Mutex
	tenants []string
	users   []User
	sets    atomic.Pointer[loginSet]
	// denied counts logins refused for asking for a tenant the user may not use.
	denied atomic.Uint64
	// failed counts logins that did not get past the user and password check.
	failed atomic.Uint64
	logf   func(string, ...any)
	logged onceLog
}

// loginSet is what changes together when the users are reloaded.
type loginSet struct {
	static *auth.Static
	// allow lists the tenants of each restricted user. Others may use all.
	allow map[string]map[string]bool
}

func newLogins(users []User, tenants []string, logf func(string, ...any)) (*logins, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	l := &logins{logf: logf, logged: onceLog{limit: 100}}
	return l, l.set(users, tenants)
}

// set replaces the users, the tenants, or both; nil keeps what there is. It
// changes nothing if the two do not fit together.
func (l *logins) set(users []User, tenants []string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if users == nil {
		users = l.users
	}
	if tenants == nil {
		tenants = l.tenants
	}
	if len(users) == 0 {
		return errors.New("proxy: no users")
	}
	known := map[string]bool{}
	for _, t := range tenants {
		known[t] = true
	}
	set := &loginSet{allow: map[string]map[string]bool{}}
	static := make([]auth.StaticUser, len(users))
	for i, u := range users {
		// SCRAM is checked for every tenant, and the tenant afterwards, so that
		// only a client that knows the password learns what it may use.
		static[i] = auth.StaticUser{Username: u.Name, Verifier: u.verifier, Databases: tenants}
		for _, t := range u.Tenants {
			if !known[t] {
				return fmt.Errorf("proxy: user %q is limited to tenant %q, which is not in -tenants", u.Name, t)
			}
			if set.allow[u.Name] == nil {
				set.allow[u.Name] = map[string]bool{}
			}
			set.allow[u.Name][t] = true
		}
	}
	s, err := auth.NewStatic(static)
	if err != nil {
		return fmt.Errorf("proxy: users: %w", err)
	}
	set.static = s
	l.users, l.tenants = users, tenants
	l.sets.Store(set)
	return nil
}

// login checks a client with SCRAM against the users of the moment, then that
// the user may use the tenant.
func (l *logins) login(ctx context.Context, r listener.StartupRequest, res listener.StartupResult[server.ResolvedStartup], ex protocol.Exchange) (listener.AuthenticationResult, error) {
	if r.Options.PassthroughUser {
		return listener.AuthenticationResult{}, listener.ErrUnsupportedAuthOption
	}
	set := l.sets.Load()
	if err := set.static.Authenticate(ctx, r.User, res.LogicalDatabase, ex); err != nil {
		l.failed.Add(1)
		if l.logged.first("fail\x00" + r.User) {
			l.logf("login as user %.64q for tenant %.64q failed: %v. The proxy knows the users of its auth file (logged once per user)", r.User, res.LogicalDatabase, err)
		}
		// The library would tell the client only "could not establish
		// connection". Say what PostgreSQL says, which, like PostgreSQL, does not
		// tell an unknown user from a wrong password. Not after an error of the
		// connection itself: there is nobody to tell.
		if errors.Is(err, listener.ErrInvalidCredentials) {
			_ = ex.Send(&pgproto3.ErrorResponse{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "28P01",
				Message: fmt.Sprintf("password authentication failed for user %.64q", r.User),
				Hint:    "walpin checks the user and password against its own auth file, not the database's."})
		}
		return listener.AuthenticationResult{}, err
	}
	if allowed := set.allow[r.User]; allowed != nil && !allowed[res.LogicalDatabase] {
		l.denied.Add(1)
		if l.logged.first(r.User + "\x00" + res.LogicalDatabase) {
			l.logf("user %.64q asked for tenant %.64q, which it may not use (logged once)", r.User, res.LogicalDatabase)
		}
		if err := ex.Send(&pgproto3.ErrorResponse{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "28000",
			Message: fmt.Sprintf("user %.64q may not connect to tenant %.64q", r.User, res.LogicalDatabase),
			Hint:    "The tenants of a user are set in the auth file."}); err != nil {
			return listener.AuthenticationResult{}, err
		}
		return listener.AuthenticationResult{}, listener.ErrAuthenticationFailed
	}
	return listener.AuthenticationResult{Service: r.User}, nil
}

// SetUsers replaces the users that may log in. Connections already open stay.
// A proxy started without users cannot be given any.
func (p *Proxy) SetUsers(users []User) error {
	if p.logins == nil {
		return errors.New("proxy: started without users")
	}
	if len(users) == 0 {
		return errors.New("proxy: no users")
	}
	return p.logins.set(users, nil)
}

// Reload replaces the tenants, the users, or both, while the proxy runs; a nil
// one is kept. Nothing changes if they do not fit together. Connections already
// open stay.
func (p *Proxy) Reload(tenants []string, users []User) error {
	if tenants != nil && len(tenants) == 0 {
		return errors.New("proxy: at least one tenant is required")
	}
	if users != nil && p.logins == nil {
		return errors.New("proxy: started without users")
	}
	if p.logins != nil {
		if err := p.logins.set(users, tenants); err != nil {
			return err
		}
	}
	if tenants != nil {
		p.inv.SetTenants(tenants)
	}
	return nil
}

// localUser accepts only the role the proxy itself runs as. It is a stopgap
// until real authentication exists, so it is paired with the loopback check.
func localUser(user string, refused func(asked string)) func(context.Context, listener.StartupRequest, listener.StartupResult[server.ResolvedStartup], protocol.Exchange) (listener.AuthenticationResult, error) {
	return func(_ context.Context, r listener.StartupRequest, _ listener.StartupResult[server.ResolvedStartup], ex protocol.Exchange) (listener.AuthenticationResult, error) {
		if r.User != user {
			if refused != nil {
				refused(r.User)
			}
			// The accepted user is not named: this listener has no password.
			_ = ex.Send(&pgproto3.ErrorResponse{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "28000",
				Message: fmt.Sprintf("user %.64q may not log in to this walpin proxy", r.User),
				Hint:    "The proxy runs without an auth file, so it accepts one user only: the one it connects to the databases with. Its log names it."})
			return listener.AuthenticationResult{}, errors.New("client role must match the proxy's role")
		}
		if r.Options.PassthroughUser {
			return listener.AuthenticationResult{}, listener.ErrUnsupportedAuthOption
		}
		return listener.AuthenticationResult{Service: user}, nil
	}
}

type registry struct {
	mu       sync.Mutex
	changed  *sync.Cond
	sessions map[string]session.SessionHandle
}

func newRegistry() *registry {
	r := &registry{sessions: map[string]session.SessionHandle{}}
	r.changed = sync.NewCond(&r.mu)
	return r
}

func (r *registry) Register(id string, s session.SessionHandle) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessions[id] = s
}

func (r *registry) Delete(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.sessions, id)
	r.changed.Broadcast()
}

func (r *registry) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sessions)
}

func (r *registry) Get(id string) (session.SessionHandle, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[id]
	return s, ok
}

func (r *registry) Wait() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for len(r.sessions) != 0 {
		r.changed.Wait()
	}
}
