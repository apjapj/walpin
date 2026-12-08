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
	// Users enables SCRAM-SHA-256 login. Every user may connect to every tenant.
	Users []User
	// TLS, if set, makes TLS mandatory for clients.
	TLS       *tls.Config
	Tenants   []string
	Preferred func(tenant string) pin.Cluster
	Logf      func(format string, args ...any)
	// MaxConns per cluster. Default 20.
	MaxConns int32
	// AllowIgnoredSettings lets in a client whose login settings will not take
	// effect, with a warning, instead of refusing it.
	AllowIgnoredSettings bool
}

// Registrar records a holder on both clusters.
type Registrar interface {
	Register(ctx context.Context, holder pin.HolderID) error
}

// Proxy is a running proxy.
type Proxy struct {
	inv      *Inventory
	logins   *logins // nil without users
	fenced   chan struct{}
	stopBeat context.CancelFunc
	server   *server.Server
	sessions *registry
	backends []*pgbackend.Runtime
	done     chan error
	once     sync.Once
	refusal  sync.Once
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
	if o.Guard == nil {
		return nil, errors.New("proxy: Guard is required")
	}
	if o.LeaseTTL <= 0 {
		o.LeaseTTL = 10 * time.Second
	}
	p := &Proxy{sessions: newRegistry(), done: make(chan error, 1), fenced: make(chan struct{})}
	fail := func(err error) (*Proxy, error) { p.closeBackends(); return nil, err }
	p.stopBeat = func() {}

	var user string
	var statuses map[string]string
	rt := map[pin.Cluster]*pgbackend.Runtime{}
	for _, c := range []struct {
		name pin.Cluster
		dsn  string
	}{{pin.Blue, o.BlueDSN}, {pin.Green, o.GreenDSN}} {
		cfg, err := pgxpool.ParseConfig(c.dsn)
		if err != nil {
			return fail(fmt.Errorf("%s: invalid connection string", c.name))
		}
		cfg.MaxConns = o.MaxConns
		pg, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			return fail(fmt.Errorf("%s: could not create pool", c.name))
		}
		if _, ok := o.Store.(pin.Epochal); ok {
			var have bool
			err := pg.QueryRow(ctx, "SELECT to_regprocedure('walpin.enter(text,text,integer)') IS NOT NULL"+
				" AND coalesce(has_table_privilege(to_regclass('walpin.store'), 'SELECT'), false)").Scan(&have)
			if err == nil && !have {
				err = errors.New("run deploy/sql/guard.sql and its grants again: this version needs a newer one")
			}
			if err != nil {
				pg.Close()
				return fail(fmt.Errorf("%s: %w", c.name, err))
			}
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
		Holder: o.Store.Holder(),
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
	// Register before the first heartbeat and before any client can connect.
	if err := o.Guard.Register(ctx, o.Store.Holder()); err != nil {
		return fail(err)
	}
	if err := o.Store.Heartbeat(ctx, o.LeaseTTL); err != nil {
		return fail(fmt.Errorf("first heartbeat: %w", err))
	}
	// With users, SCRAM against them; without, only the proxy's own role, which
	// checkListen allows on loopback alone.
	login := localUser(user)
	if len(o.Users) > 0 {
		if p.logins, err = newLogins(o.Users, o.Tenants); err != nil {
			return fail(err)
		}
		login = p.logins.login
	}
	srv, err := server.NewServer(ctx, server.Config{
		ListenAddress:              o.Listen,
		AuthenticationMessageLimit: 16 << 10,
		StartupTimeout:             10 * time.Second,
		MaxPendingConnections:      100,
		Admission:                  limiter.New(limiter.Params{GlobalLimit: 1000, DefaultServiceMax: 1000}),
		Authenticate:               inv.checkSettings(login, o.AllowIgnoredSettings),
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
func (p *Proxy) WriteMetrics(w io.Writer) { p.inv.WriteMetrics(w) }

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
		refused, differs := startupProblems(r.Parameters, i.cfg.Statuses)
		tenant := res.LogicalDatabase
		for _, name := range differs {
			i.ignored(atLogin, tenant, name, "differs from the server's, which applies")
		}
		if allow {
			for _, name := range refused {
				i.ignored(atLogin, tenant, name, "was sent at login and is not applied")
			}
			return auth, nil
		}
		if len(refused) == 0 {
			return auth, nil
		}
		i.stats.refusedLogins.Add(1)
		why := "walpin cannot apply these connection settings: " + quoteNames(refused)
		if i.atLoginLog.first("refused\x00" + tenant + "\x00" + why) {
			i.cfg.Logf("tenant %.64q: login refused: %s (logged once)", tenant, why)
		}
		if err := ex.Send(&pgproto3.ErrorResponse{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "0A000",
			Message: why, Hint: "Remove them, set them inside each transaction, or start the proxy with -allow-ignored-settings."}); err != nil {
			return listener.AuthenticationResult{}, err
		}
		return listener.AuthenticationResult{}, listener.ErrAuthenticationFailed
	}
}

// logins holds the users that may log in, replaceable while the proxy runs.
type logins struct {
	tenants []string
	users   atomic.Pointer[auth.Static]
}

func newLogins(users []User, tenants []string) (*logins, error) {
	l := &logins{tenants: tenants}
	return l, l.set(users)
}

func (l *logins) set(users []User) error {
	if len(users) == 0 {
		return errors.New("proxy: no users")
	}
	static := make([]auth.StaticUser, len(users))
	for i, u := range users {
		static[i] = auth.StaticUser{Username: u.Name, Verifier: u.verifier, Databases: l.tenants}
	}
	s, err := auth.NewStatic(static)
	if err != nil {
		return fmt.Errorf("proxy: users: %w", err)
	}
	l.users.Store(s)
	return nil
}

// login checks a client with SCRAM against the users of the moment.
func (l *logins) login(ctx context.Context, r listener.StartupRequest, res listener.StartupResult[server.ResolvedStartup], ex protocol.Exchange) (listener.AuthenticationResult, error) {
	if r.Options.PassthroughUser {
		return listener.AuthenticationResult{}, listener.ErrUnsupportedAuthOption
	}
	if err := l.users.Load().Authenticate(ctx, r.User, res.LogicalDatabase, ex); err != nil {
		return listener.AuthenticationResult{}, err
	}
	return listener.AuthenticationResult{Service: r.User}, nil
}

// SetUsers replaces the users that may log in. Connections already open stay.
// A proxy started without users cannot be given any.
func (p *Proxy) SetUsers(users []User) error {
	if p.logins == nil {
		return errors.New("proxy: started without users")
	}
	return p.logins.set(users)
}

// localUser accepts only the role the proxy itself runs as. It is a stopgap
// until real authentication exists, so it is paired with the loopback check.
func localUser(user string) func(context.Context, listener.StartupRequest, listener.StartupResult[server.ResolvedStartup], protocol.Exchange) (listener.AuthenticationResult, error) {
	return func(_ context.Context, r listener.StartupRequest, _ listener.StartupResult[server.ResolvedStartup], _ protocol.Exchange) (listener.AuthenticationResult, error) {
		if r.User != user {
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
