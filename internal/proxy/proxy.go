// Package proxy routes each client transaction to the cluster that owns its
// tenant's pin, and records where the transaction ended so the pin can be
// released once the other cluster has caught up.
//
// It is built on github.com/DataDog/pg-proxy: one logical database per tenant,
// whose backend wraps that library's backend for each cluster. The library
// asks its backend for a connection when a transaction starts and releases it
// when the transaction ends, which is where the pin is taken and completed.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DataDog/pg-proxy/pkg/link"
	"github.com/DataDog/pg-proxy/pkg/server"
	"github.com/DataDog/pg-proxy/pkg/session"
	"github.com/DataDog/pg-proxy/pkg/topology"

	"github.com/apjapj/walpin/internal/pin"
)

// LSNSource reads a cluster's current WAL position.
type LSNSource interface {
	CurrentLSN(ctx context.Context, cluster pin.Cluster) (pin.LSN, error)
}

// Config wires an Inventory.
type Config struct {
	Store pin.Store
	// Blue and Green check connections out of each cluster.
	Blue, Green session.Backend
	// Statuses are the parameter statuses sent to clients at startup.
	Statuses map[string]string
	LSN      LSNSource
	// Tenants are the logical database names clients may connect to.
	Tenants []string
	// Preferred says which cluster a tenant's next transaction should use if it
	// is not pinned. It is called for every transaction.
	Preferred func(tenant string) pin.Cluster
	// Logf receives warnings. Nil discards.
	Logf func(format string, args ...any)
	// BeginWait is how long a transaction that cannot start is retried before
	// it fails. A failure ends the client's session (the library closes it), so
	// this lets a short outage of the pin store or a cluster pass unnoticed.
	// Zero fails at once.
	BeginWait time.Duration
	// RecordTimeout bounds recording a transaction's end position and entering
	// or leaving the guard. Default 5s.
	RecordTimeout time.Duration
	// ClusterTimeout bounds forwarding a client's cancel request to a cluster.
	// Zero means 5s.
	ClusterTimeout time.Duration
	// Holder is this proxy's identity, as registered on both clusters. It is
	// quoted into SQL, so it must be letters and digits only.
	Holder pin.HolderID
	// Refused is called when a cluster says the holder is fenced or not
	// registered. It may be called more than once, and from any session.
	Refused func(cluster pin.Cluster)
	// Stale is called when a cluster says the pin store that recorded a
	// transaction is out of date. It may be called more than once.
	Stale func(cluster pin.Cluster)
	// ReportSessionState asks the cluster, after every transaction, what the
	// client left on the connection that the proxy is about to remove
	// (temporary tables, session advisory locks, LISTEN, SQL PREPARE, WITH HOLD
	// cursors), counts it and logs it once for each tenant and kind.
	ReportSessionState bool
	// Reenter names the clusters whose guard has walpin.reenter (0.47.0 or
	// later). There the proxy records a server connection's backend on its
	// first checkout only. Elsewhere it calls walpin.enter every time.
	Reenter map[pin.Cluster]bool
	// NoReadDetection stops the proxy asking the cluster for the connection's
	// WAL count after every transaction. Every transaction then counts as a
	// write, as on a server older than PostgreSQL 18: safe, but pins last longer.
	NoReadDetection bool
	// WriteWindow: after a transaction of a tenant is measured to have written,
	// the tenant's transactions are counted as writes for this long without
	// asking the cluster. Zero always asks.
	WriteWindow time.Duration
	// TenantMaxConns is the most transactions one tenant may have open at
	// once, each of which holds a cluster connection. Further ones wait, for
	// up to TenantMaxWait (default 30s), and then fail. Zero is no limit: one
	// tenant can then use every connection to a cluster.
	TenantMaxConns int
	TenantMaxWait  time.Duration
}

// Inventory implements server.Inventory: one logical database per tenant.
type Inventory struct {
	cfg Config
	// lastWrite: tenant -> *atomic.Int64, when it was last measured to write.
	lastWrite sync.Map
	// tenants is replaced whole when the list is reloaded.
	tenants atomic.Pointer[map[string]bool]
	stats   stats
	retry   *retrier
	// ending counts transactions whose release is still running in the
	// background, see pinLink.Release.
	ending sync.WaitGroup
	// What has been logged already, see onceLog.
	atLoginLog, sessionLog, retryLog, leftLog onceLog
	lsn                                       *sharedLSN
	caps                                      *tenantCaps
	giveUpLog                                 throttle
	// states holds what is applied to each client session's transactions,
	// by the name given to it at login. pending are those not yet registered.
	states    sync.Map
	pendingMu sync.Mutex
	pending   map[string]time.Time
}

// Close waits for transactions that are still ending, then makes a last attempt
// to record those that are still pending.
// Call it once no sessions remain, and before closing the store.
func (i *Inventory) Close() {
	i.ending.Wait()
	i.retry.close()
}

// stats counts what the proxy did since it started.
type stats struct {
	// txns[cluster][kind]: kind 0 read, 1 write, 2 unknown and 3 assumed (both counted as writes).
	txns        [2][4]atomic.Uint64
	beginErrors atomic.Uint64
	// clients is the number of client connections that are logged in now.
	clients atomic.Int64
	// beginRetries counts Begin attempts that failed and were tried again.
	beginRetries atomic.Uint64
	// beginWaited counts transactions that started after at least one retry;
	// beginWaitMax is the longest such wait, in nanoseconds.
	beginWaited  atomic.Uint64
	beginWaitMax atomic.Int64
	// returnWaitTimeouts counts transactions that took another connection
	// because the session's last one was not back within returnWait.
	returnWaitTimeouts atomic.Uint64
	// refusedLogins counts logins turned away for their settings; ignored
	// counts settings a client asked for and did not get, at login or later.
	refusedLogins atomic.Uint64
	ignored       [2]atomic.Uint64
	// sessionState counts transactions that left session state, by kind.
	sessionState [5]atomic.Uint64 // one for each of sessionKinds
}

func clusterIndex(c pin.Cluster) int {
	if c == pin.Green {
		return 1
	}
	return 0
}

// WriteMetrics writes the proxy's counters in the Prometheus text format.
func (i *Inventory) WriteMetrics(w io.Writer) {
	fmt.Fprintln(w, "# HELP walpin_proxy_transactions_total Transactions run through the proxy, by cluster and kind. Unknown ones (the cluster gave no count of WAL records: PostgreSQL 17 or older, or it could not be read) and assumed ones (the tenant was seen to write within -write-window, so the cluster was not asked) are treated as writes.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_transactions_total counter")
	for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
		for k, name := range []string{"read", "write", "unknown", "assumed"} {
			fmt.Fprintf(w, "walpin_proxy_transactions_total{cluster=%q,kind=%q} %d\n", c, name, i.stats.txns[clusterIndex(c)][k].Load())
		}
	}
	fmt.Fprintln(w, "# HELP walpin_proxy_client_connections Client connections logged in to this proxy now. Zero on every proxy means no application uses walpin any more.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_client_connections gauge")
	fmt.Fprintf(w, "walpin_proxy_client_connections %d\n", i.stats.clients.Load())
	fmt.Fprintln(w, "# HELP walpin_proxy_begin_errors_total Transactions refused because a pin or connection could not be taken.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_begin_errors_total counter")
	fmt.Fprintf(w, "walpin_proxy_begin_errors_total %d\n", i.stats.beginErrors.Load())
	fmt.Fprintln(w, "# HELP walpin_proxy_begin_retries_total Attempts to start a transaction that failed and were tried again within -begin-wait.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_begin_retries_total counter")
	fmt.Fprintf(w, "walpin_proxy_begin_retries_total %d\n", i.stats.beginRetries.Load())
	fmt.Fprintln(w, "# HELP walpin_proxy_return_wait_timeouts_total Transactions that took another server connection because the one of the session's last transaction was not back in the pool in time.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_return_wait_timeouts_total counter")
	fmt.Fprintf(w, "walpin_proxy_return_wait_timeouts_total %d\n", i.stats.returnWaitTimeouts.Load())
	fmt.Fprintln(w, "# HELP walpin_proxy_begin_waited_total Transactions that started after at least one retry.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_begin_waited_total counter")
	fmt.Fprintf(w, "walpin_proxy_begin_waited_total %d\n", i.stats.beginWaited.Load())
	fmt.Fprintln(w, "# HELP walpin_proxy_begin_wait_max_seconds The longest a transaction waited, after retries, and then started, since the proxy started. Set -begin-wait above the longest failover; compare.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_begin_wait_max_seconds gauge")
	fmt.Fprintf(w, "walpin_proxy_begin_wait_max_seconds %.3f\n", time.Duration(i.stats.beginWaitMax.Load()).Seconds())
	fmt.Fprintln(w, "# HELP walpin_proxy_refused_logins_total Logins refused for asking for settings the proxy cannot apply.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_refused_logins_total counter")
	fmt.Fprintf(w, "walpin_proxy_refused_logins_total %d\n", i.stats.refusedLogins.Load())
	fmt.Fprintln(w, "# HELP walpin_proxy_ignored_settings_total Client settings that did not take effect, by when they were made.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_ignored_settings_total counter")
	fmt.Fprintf(w, "walpin_proxy_ignored_settings_total{when=\"login\"} %d\n", i.stats.ignored[atLogin].Load())
	fmt.Fprintf(w, "walpin_proxy_ignored_settings_total{when=\"session\"} %d\n", i.stats.ignored[inSession].Load())
	if i.cfg.ReportSessionState {
		fmt.Fprintln(w, "# HELP walpin_proxy_session_state_total Transactions that left session state on the connection, which the proxy removed, by kind (-report-session-state).")
		fmt.Fprintln(w, "# TYPE walpin_proxy_session_state_total counter")
		for k, kind := range sessionKinds {
			fmt.Fprintf(w, "walpin_proxy_session_state_total{kind=%q} %d\n", kind.name, i.stats.sessionState[k].Load())
		}
	}
	if i.caps.max > 0 {
		fmt.Fprintln(w, "# HELP walpin_proxy_tenant_limit_waits_total Transactions that waited because their tenant had -tenant-max-conns open already.")
		fmt.Fprintln(w, "# TYPE walpin_proxy_tenant_limit_waits_total counter")
		fmt.Fprintf(w, "walpin_proxy_tenant_limit_waits_total %d\n", i.caps.waits.Load())
		fmt.Fprintln(w, "# HELP walpin_proxy_tenant_limit_timeouts_total Transactions that failed after waiting -tenant-max-wait for a place.")
		fmt.Fprintln(w, "# TYPE walpin_proxy_tenant_limit_timeouts_total counter")
		fmt.Fprintf(w, "walpin_proxy_tenant_limit_timeouts_total %d\n", i.caps.timeouts.Load())
	}
	fmt.Fprintln(w, "# HELP walpin_proxy_position_reads_total Reads of a cluster's WAL position, made when transactions that wrote end. Several transactions share one read.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_position_reads_total counter")
	fmt.Fprintf(w, "walpin_proxy_position_reads_total %d\n", i.lsn.reads.Load())
	fmt.Fprintln(w, "# HELP walpin_proxy_position_calls_total Transactions that asked for a cluster's WAL position.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_position_calls_total counter")
	fmt.Fprintf(w, "walpin_proxy_position_calls_total %d\n", i.lsn.callers.Load())
	fmt.Fprintln(w, "# HELP walpin_proxy_pending_completions Ended transactions not yet recorded in the pin store; the proxy is retrying them.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_pending_completions gauge")
	fmt.Fprintf(w, "walpin_proxy_pending_completions %d\n", i.retry.pending.Load())
}

var _ server.Inventory = (*Inventory)(nil)

// New checks cfg and returns an Inventory.
func New(cfg Config) (*Inventory, error) {
	if cfg.Store == nil || cfg.Blue == nil || cfg.Green == nil || cfg.LSN == nil || cfg.Preferred == nil {
		return nil, fmt.Errorf("proxy: Store, Blue, Green, LSN and Preferred are required")
	}
	for _, r := range cfg.Holder {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			return nil, fmt.Errorf("proxy: holder %q must be letters and digits only", cfg.Holder)
		}
	}
	if cfg.Holder == "" {
		return nil, fmt.Errorf("proxy: Holder is required")
	}
	if len(cfg.Tenants) == 0 {
		return nil, fmt.Errorf("proxy: at least one tenant is required")
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.RecordTimeout <= 0 {
		cfg.RecordTimeout = 5 * time.Second
	}
	if cfg.ClusterTimeout <= 0 {
		cfg.ClusterTimeout = 5 * time.Second
	}
	i := &Inventory{cfg: cfg, retry: newRetrier(), atLoginLog: onceLog{limit: 100}, retryLog: onceLog{limit: 1000}, leftLog: onceLog{limit: 1000}, pending: map[string]time.Time{}}
	i.caps = &tenantCaps{max: cfg.TenantMaxConns, wait: cfg.TenantMaxWait}
	if i.caps.wait <= 0 {
		i.caps.wait = 30 * time.Second
	}
	// Transactions that end together share one read of the cluster's position.
	i.lsn = &sharedLSN{src: cfg.LSN, timeout: i.cfg.RecordTimeout}
	i.cfg.LSN = i.lsn
	i.SetTenants(cfg.Tenants)
	return i, nil
}

// SetTenants replaces the tenants clients may connect to. Sessions already open
// stay, also those of a tenant no longer listed.
func (i *Inventory) SetTenants(names []string) {
	m := make(map[string]bool, len(names))
	for _, t := range names {
		m[t] = true
	}
	i.tenants.Store(&m)
}

func (i *Inventory) serves(tenant string) bool { return (*i.tenants.Load())[tenant] }

// GetLogicalDatabase accepts exactly the configured tenants.
func (i *Inventory) GetLogicalDatabase(name string) (topology.LogicalDatabase, bool) {
	if !i.serves(name) {
		return topology.LogicalDatabase{}, false
	}
	return topology.LogicalDatabase{Cluster: name}, true
}

// GetBackend returns the backend of one tenant. The cluster name is the tenant.
func (i *Inventory) GetBackend(tenant string) (server.Backend, bool) {
	if !i.serves(tenant) {
		return nil, false
	}
	return &tenantBackend{pb: &pinBackend{inv: i, tenant: tenant}}, true
}

type tenantBackend struct{ pb *pinBackend }

func (b *tenantBackend) SessionBackend() session.Backend { return b.pb }

// ParameterStatuses are the same for every tenant: both clusters are the same
// database.
func (b *tenantBackend) ParameterStatuses() map[string]string { return b.pb.inv.cfg.Statuses }

// CanPerformDynamicRouting is always false: replicas are not used.
func (b *tenantBackend) CanPerformDynamicRouting(bool) bool { return false }

type pinBackend struct {
	inv    *Inventory
	tenant string
}

var _ session.Backend = (*pinBackend)(nil)

func (b *pinBackend) LoadShedder() session.LoadShedder { return b.inv.cfg.Blue.LoadShedder() }

// Checkout is called when a client transaction starts. It takes the pin, so the
// transaction runs on the cluster that owns the tenant.
//
// An error here ends the client's session, because the library closes it. So
// a failure that may pass (the pin store or a cluster unreachable for a moment)
// is retried for up to BeginWait first. A drain does not come here: the store's
// Begin waits for it to end.
func (b *pinBackend) Checkout(ctx context.Context, req session.LinkRequest) (session.AcquiredLink, error) {
	free, err := b.inv.caps.take(ctx, b.tenant)
	if err != nil {
		b.inv.stats.beginErrors.Add(1)
		if b.inv.giveUpLog.allow(time.Now()) {
			b.inv.cfg.Logf("tenant %.64q: %v, the client's session ends (logged at most once a second)", b.tenant, err)
		}
		return session.AcquiredLink{}, rejectError(err)
	}
	ac, err := b.checkout(ctx, req)
	if err != nil {
		free()
		return ac, err
	}
	// The place is free again when the cluster connection is returned.
	ac.Link.(*pinLink).free = free
	return ac, nil
}

func (b *pinBackend) checkout(ctx context.Context, req session.LinkRequest) (session.AcquiredLink, error) {
	wait := b.inv.cfg.BeginWait
	start := time.Now()
	delay := 20 * time.Millisecond
	attempts := 0
	for {
		l, transient, err := b.acquire(ctx, req)
		if err == nil {
			if attempts > 0 {
				b.waited(time.Since(start))
			}
			return l, nil
		}
		left := wait - time.Since(start)
		if !transient || left <= 0 || ctx.Err() != nil {
			if transient {
				b.inv.stats.beginErrors.Add(1)
				if wait > 0 && b.inv.giveUpLog.allow(time.Now()) {
					b.inv.cfg.Logf("tenant %.64q: gave up starting a transaction after %v (-begin-wait %v), the client's session ends: %v (logged at most once a second)",
						b.tenant, time.Since(start).Round(time.Millisecond), wait, strings.TrimSpace(err.Error()))
				}
				err = rejectError(err)
			}
			return session.AcquiredLink{}, err
		}
		attempts++
		b.inv.stats.beginRetries.Add(1)
		if b.inv.retryLog.first(b.tenant) {
			b.inv.cfg.Logf("tenant %.64q: cannot start a transaction, retrying for up to %v: %v (logged once)", b.tenant, wait, strings.TrimSpace(err.Error()))
		}
		select {
		case <-time.After(min(delay, left)):
		case <-ctx.Done():
			b.inv.stats.beginErrors.Add(1)
			return session.AcquiredLink{}, err // the client has gone
		}
		delay = min(delay*2, 500*time.Millisecond)
	}
}

// waited records a transaction that started after retries. A wait longer than
// any before is logged, which is how an operator reads off a failover's length.
func (b *pinBackend) waited(d time.Duration) {
	st := &b.inv.stats
	st.beginWaited.Add(1)
	for {
		old := st.beginWaitMax.Load()
		if int64(d) <= old {
			return
		}
		if st.beginWaitMax.CompareAndSwap(old, int64(d)) {
			b.inv.cfg.Logf("tenant %.64q: a transaction started after waiting %v, the longest so far (-begin-wait is %v)",
				b.tenant, d.Round(time.Millisecond), b.inv.cfg.BeginWait)
			return
		}
	}
}

// acquire is one attempt. transient says that the failure may pass, so another
// attempt is worth making: nothing ran and nothing was refused for good.
func (b *pinBackend) acquire(ctx context.Context, req session.LinkRequest) (_ session.AcquiredLink, transient bool, _ error) {
	cfg := b.inv.cfg
	var owner pin.Cluster
	var tok pin.Token
	var epoch pin.Epoch
	var err error
	if es, ok := cfg.Store.(pin.Epochal); ok {
		owner, tok, epoch, err = es.BeginEpoch(ctx, b.tenant, cfg.Preferred(b.tenant))
	} else {
		owner, tok, err = cfg.Store.Begin(ctx, b.tenant, cfg.Preferred(b.tenant))
	}
	if err == nil && !validSystem(epoch.System) {
		err = fmt.Errorf("pin store: unexpected system identifier %q", epoch.System)
	}
	if err != nil {
		stored := !errors.Is(err, pin.ErrFenced) && !errors.Is(err, pin.ErrStaleStore) && ctx.Err() == nil
		if !stored {
			b.inv.stats.beginErrors.Add(1)
		}
		return session.AcquiredLink{}, stored, fmt.Errorf("tenant %q: %w", b.tenant, err)
	}
	inner := cfg.Blue
	if owner == pin.Green {
		inner = cfg.Green
	}
	// The session's last connection may still be on its way back to the pool:
	// taking another now would open one more than the session needs.
	st := b.inv.stateOf(req)
	if st.awaitReturn(ctx, returnWait) {
		b.inv.stats.returnWaitTimeouts.Add(1)
	}
	ac, err := inner.Checkout(ctx, req)
	if err != nil {
		// Nothing ran, so nothing was written.
		b.finish(b.completeRead(tok))
		retry := ctx.Err() == nil
		if !retry {
			b.inv.stats.beginErrors.Add(1)
		}
		return session.AcquiredLink{}, retry, fmt.Errorf("tenant %q on %s: %w", b.tenant, owner, err)
	}
	l := ac.Link
	pl := &pinLink{Link: l, b: b, owner: owner, tok: tok, epoch: epoch}
	pl.state = st
	// The guard: while this connection is checked out the cluster knows a live
	// holder is using it, so a fence waits for it, and a fenced holder is
	// refused before it runs anything.
	// The flush makes the connection's WAL count current for the next statement.
	// Then the client's settings, which must not hold up the guard, and the
	// values that result, to tell later what the client changed.
	apply := st.statement()
	if apply != "" {
		apply += "; "
	}
	// enter records the backend on the cluster, for the reaper to wait for. Once
	// it has succeeded on a server connection the record is there for as long as
	// the backend lives, so later checkouts skip looking it up.
	call := enterCall(cfg.Holder, epoch)
	if cfg.Reenter[owner] && pl.recorded() {
		call = reenterCall(cfg.Holder, epoch)
	}
	start, err := pl.query(ctx, "SELECT pg_stat_force_next_flush(), "+call+"; "+apply+watchedValues)
	pl.start = start
	if err != nil {
		b.inv.stats.beginErrors.Add(1)
		if refused(err) && cfg.Refused != nil {
			cfg.Refused(owner)
		}
		// The guard's own refusals hold nothing. After any other failure the
		// connection may still hold its locks, so it must not be reused.
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != "55000" {
			l.ForceClose()
		}
		l.Release() // nothing ran
		if stale(err) {
			// The record stays in the old store. Ending it now could reach the
			// new one, where the same number may be another transaction.
			if cfg.Stale != nil {
				cfg.Stale(owner)
			}
		} else {
			b.finish(b.completeRead(tok))
		}
		what := "guard"
		if apply != "" {
			what = "guard or client settings"
		}
		return session.AcquiredLink{}, false, fmt.Errorf("tenant %q on %s: %s: %w", b.tenant, owner, what, err)
	}
	pl.entered = true
	pl.keepRecorded()
	// Where the connection's WAL count stood when its last transaction through
	// this proxy ended. If there is none, the transaction will count as a write.
	if pl.countsWAL() {
		pl.walBefore = pl.walKept()
		// No count is kept on a connection's first use and after a transaction
		// that was assumed to write. If this one will be asked about, the count
		// is read now, which the flush in the statement above has made current:
		// one more round trip for these few, so that a read is seen as a read
		// and a write opens the tenant's write window at once. Before 0.48.0
		// they counted as "unknown".
		if pl.walBefore == "" {
			if b.inv.wroteLately(b.tenant) {
				// Not asked about, even if the window closes while it runs:
				// it has no count to compare with.
				pl.inWindow = true
			} else if n, err := pl.query(ctx, walRecords); err == nil {
				pl.walBefore = n
			}
		}
	}
	return session.AcquiredLink{Link: pl, Meta: ac.Meta}, false, nil
}

// pinLink is a checked-out connection that records the end of its transaction.
// A transaction counts as a write unless the cluster's count of WAL records
// written by the connection did not move while it was checked out; only then is
// it a read, and it leaves the pin as it was.
type pinLink struct {
	link.Link
	b     *pinBackend
	owner pin.Cluster
	tok   pin.Token
	// epoch is that of the store server that recorded the transaction, or zero.
	epoch pin.Epoch
	once  sync.Once
	// entered is set once walpin.enter has succeeded on the connection.
	entered bool
	// walBefore is the connection's count of WAL records when its last
	// transaction ended, or empty if unknown.
	walBefore string
	// inWindow is set for a transaction that began inside its tenant's write
	// window on a connection with no count kept: it is assumed to write.
	inWindow bool
	// state is the client session's; start holds the watched settings as the
	// transaction began, after the client's were applied.
	state *state
	start string
	// free gives back the tenant's place under TenantMaxConns.
	free func()
	// returned is closed, once, when the connection is back in the pool after
	// a release that went on in the background; nil otherwise.
	returned chan struct{}
	back     sync.Once
}

// returnWait is the longest a transaction waits for the connection of the
// session's last one to be back in the pool before it takes another.
const returnWait = 100 * time.Millisecond

// walRecords reads how many WAL records this connection's backend has written.
// It is only current after a statement that ran pg_stat_force_next_flush. It
// needs PostgreSQL 18; on an older server it is not sent and every transaction
// counts as a write.
//
// It is read once for each transaction, after it, and kept on the connection
// as the next transaction's starting count. What ran on the connection between
// the two (the clean-up, entering the guard, the client's settings) can only
// raise the server's count, which makes a read look like a write and never the
// reverse. Asking before each transaction as well doubled the calls; at 512
// clients they held the process array lock often enough to slow the other
// cluster's apply worker (loadlab, walpin-finish, 24 December 2026).
const walRecords = "SELECT wal_records FROM pg_stat_get_backend_wal(pg_backend_pid())"

// walKey is where the count is kept in the connection's custom data.
const walKey = "walpin.wal_records"

// pgConn returns the server connection under the link, or nil.
func (l *pinLink) pgConn() *pgconn.PgConn {
	c, ok := l.Link.(connLink)
	if !ok || c.Conn() == nil || c.Conn().Conn() == nil {
		return nil
	}
	return c.Conn().Conn().PgConn()
}

// Cancel forwards a client's cancel request to the cluster, and gives up after
// the cluster timeout. The library's own waits for the cluster to close the
// cancel connection with no limit, and holds the lock that closing the link
// needs: against a cluster that had stopped answering, a client that cancelled
// its statement and left kept its session, its cluster connection and its
// place under -tenant-max-conns for as long as the silence lasted.
func (l *pinLink) Cancel() error {
	c := l.pgConn()
	if c == nil {
		return l.Link.Cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), l.b.inv.cfg.ClusterTimeout)
	defer cancel()
	return c.CancelRequest(ctx)
}

// sawWrite notes that a transaction of the tenant was measured to have written.
func (i *Inventory) sawWrite(tenant string) {
	if i.cfg.WriteWindow <= 0 {
		return
	}
	v, _ := i.lastWrite.LoadOrStore(tenant, new(atomic.Int64))
	v.(*atomic.Int64).Store(time.Now().UnixNano())
}

// wroteLately reports whether the tenant was measured to write within WriteWindow.
// Only measured writes count: assumed ones do not keep the window open.
func (i *Inventory) wroteLately(tenant string) bool {
	if i.cfg.WriteWindow <= 0 {
		return false
	}
	v, ok := i.lastWrite.Load(tenant)
	return ok && time.Since(time.Unix(0, v.(*atomic.Int64).Load())) < i.cfg.WriteWindow
}

// countsWAL reports whether the server has per-connection WAL counts
// (PostgreSQL 18 or later, from the version it announced at login).
func (l *pinLink) countsWAL() bool {
	pc := l.pgConn()
	if pc == nil || l.b.inv.cfg.NoReadDetection {
		return false
	}
	return serverMajor(pc.ParameterStatus("server_version")) >= 18
}

// serverMajor is the major version in a server_version such as "18.1" or
// "19beta1 (Debian 19~beta1-1)", or 0.
func serverMajor(v string) int {
	n := 0
	for _, r := range v {
		if r < '0' || r > '9' {
			break
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// walKept returns the count kept on the connection, or "".
func (l *pinLink) walKept() string {
	pc := l.pgConn()
	if pc == nil {
		return ""
	}
	n, _ := pc.CustomData()[walKey].(string)
	return n
}

// keepWAL keeps the count on the connection; "" forgets it.
func (l *pinLink) keepWAL(n string) {
	if pc := l.pgConn(); pc != nil {
		pc.CustomData()[walKey] = n
	}
}

// recordedKey marks, in the connection's custom data, a server connection whose
// backend walpin.enter has recorded for the holder named there. It lives in this
// process, where no client can set it, and ends with the connection.
const recordedKey = "walpin.recorded"

// recorded reports whether walpin.enter has succeeded on this server connection
// for this proxy's holder.
func (l *pinLink) recorded() bool {
	pc := l.pgConn()
	if pc == nil {
		return false
	}
	h, _ := pc.CustomData()[recordedKey].(pin.HolderID)
	return h != "" && h == l.b.inv.cfg.Holder
}

// keepRecorded notes that the guard was entered on this server connection, which
// the first time is through walpin.enter.
func (l *pinLink) keepRecorded() {
	if pc := l.pgConn(); pc != nil {
		pc.CustomData()[recordedKey] = l.b.inv.cfg.Holder
	}
}

// scrub removes what a client's session left on the server connection, so that
// the next client, who may be another tenant's, does not find it. The library's
// own reset covers settings and roles only, and runs after this; they are reset
// here first so that the client's cannot affect the rest.
//
// It is not DISCARD ALL, which would also drop the prepared statements of the
// wire protocol that the library keeps track of. Only SQL PREPARE goes.
const scrub = "RESET SESSION AUTHORIZATION; RESET ROLE; RESET ALL; " +
	"CLOSE ALL; UNLISTEN *; SELECT pg_catalog.pg_advisory_unlock_all(); DISCARD TEMP; DISCARD SEQUENCES; " +
	"DO $walpin$ DECLARE s text; BEGIN " +
	"FOR s IN SELECT name FROM pg_catalog.pg_prepared_statements WHERE from_sql LOOP " +
	"EXECUTE pg_catalog.format('DEALLOCATE %I', s); END LOOP; END $walpin$"

// refused reports whether walpin.enter rejected the holder itself, as opposed to
// failing for some other reason.
func refused(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "55000" && strings.Contains(pg.Message, "is fenced or not registered")
}

// enterCall and leaveCall write the guard calls. The holder is letters and
// digits and the system identifier a number, so both can be quoted into SQL.
func enterCall(h pin.HolderID, e pin.Epoch) string {
	if e == (pin.Epoch{}) {
		return "walpin.enter('" + string(h) + "')"
	}
	return fmt.Sprintf("walpin.enter('%s', '%s', %d)", h, e.System, e.Timeline)
}

// reenterCall is enterCall for a server connection whose backend walpin.enter
// has already recorded for the holder.
func reenterCall(h pin.HolderID, e pin.Epoch) string {
	return "walpin.re" + strings.TrimPrefix(enterCall(h, e), "walpin.")
}

func leaveCall(h pin.HolderID, e pin.Epoch) string {
	if e == (pin.Epoch{}) {
		return "walpin.leave('" + string(h) + "')"
	}
	return fmt.Sprintf("walpin.leave('%s', %d)", h, e.Timeline)
}

func validSystem(s string) bool {
	return strings.Trim(strings.TrimPrefix(s, "-"), "0123456789") == ""
}

// stale reports whether walpin.enter rejected the pin store as out of date.
func stale(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "55000" && strings.Contains(pg.Message, pin.ErrStaleStore.Error())
}

// connLink is a link that can give up its connection.
type connLink interface{ Conn() *pgxpool.Conn }

// sql runs one statement on the checked-out connection over the simple
// protocol, outside the client's traffic. Only call it while the connection is
// idle: before the session's first message, or after the last reply.
func (l *pinLink) sql(ctx context.Context, stmt string) error {
	_, err := l.query(ctx, stmt)
	return err
}

// query is sql, returning the first column of the last result's first row.
func (l *pinLink) query(ctx context.Context, stmt string) (string, error) {
	_, last, err := l.ends(ctx, stmt)
	return last, err
}

// ends returns the first column of the first row of the first and of the last
// result.
func (l *pinLink) ends(ctx context.Context, stmt string) (first, last string, err error) {
	c, ok := l.Link.(connLink)
	if !ok || c.Conn() == nil {
		return "", "", fmt.Errorf("backend link %T does not expose its connection", l.Link)
	}
	ctx, cancel := context.WithTimeout(ctx, l.b.inv.cfg.RecordTimeout)
	defer cancel()
	results, err := c.Conn().Conn().PgConn().Exec(ctx, stmt).ReadAll()
	if err != nil || len(results) == 0 {
		return "", "", err
	}
	value := func(r *pgconn.Result) string {
		if len(r.Rows) > 0 && len(r.Rows[0]) > 0 {
			return string(r.Rows[0][0])
		}
		return ""
	}
	return value(results[0]), value(results[len(results)-1]), nil
}

// Release ends the transaction on the cluster and in the store. Once the client's
// settings are read and the guard is left, which the next transaction of the
// session depends on, the rest runs in the background, so the client's answer
// does not wait for it: the WAL count, the clean-up, returning the connection,
// reading the cluster's position and the store's durable write. Until the store
// has recorded the end the transaction's record stays, so the tenant stays
// pinned, exactly as when the store is unreachable. If the position cannot be
// read or stored the record stays.
func (l *pinLink) Release() error {
	cfg := l.b.inv.cfg
	if l.entered && l.Link.Idle() {
		// The flush makes the connection's WAL count current for the next
		// statement. The client's settings are read first, then taken off, so
		// that they cannot affect leaving the guard.
		end, _, err := l.ends(context.Background(), watchedValues+"; "+resetApplied+"; SELECT pg_stat_force_next_flush(), "+leaveCall(cfg.Holder, l.epoch))
		if err != nil {
			cfg.Logf("tenant %s: leave failed, closing the connection: %v", l.b.tenant, strings.TrimSpace(err.Error()))
			l.Link.ForceClose()
			return l.finish(false, false)
		}
		if l.start != "" {
			// What the client changed during the session: the settings the
			// proxy applies are kept for its next transactions, the others
			// reported.
			kept, other := l.state.learn(l.start, end)
			if l.state != nil {
				l.state.set(kept)
			}
			for _, name := range other {
				l.b.inv.ignored(inSession, l.b.tenant, name, "was set for the session and has been reset; set it inside each transaction")
			}
		}
		l.returned = make(chan struct{})
		l.state.willReturn(l.returned)
		l.b.inv.ending.Add(1)
		go func() {
			defer l.b.inv.ending.Done()
			if err := l.afterLeave(); err != nil {
				cfg.Logf("tenant %s: releasing the connection: %v", l.b.tenant, err)
			}
		}()
		return nil
	}
	return l.finish(false, false)
}

// afterLeave is the rest of Release for a connection that has left the guard.
func (l *pinLink) afterLeave() error {
	cfg := l.b.inv.cfg
	read, known, assumed := false, false, false
	switch {
	case !l.countsWAL():
	case l.inWindow || l.b.inv.wroteLately(l.b.tenant):
		// The tenant was seen to write a moment ago: its pin is moving anyway,
		// so the cluster is spared the question and this counts as a write.
		// The count kept on the connection is now out of date, so it is
		// forgotten: the next transaction asked about on this connection is
		// "unknown". Kept, it made that transaction look like a measured
		// write, and the next may be another tenant's: a tenant that only
		// read then had its own window opened again and again by the writes
		// of others (loadlab, walpin-finish, 25 December 2026).
		assumed = true
		l.keepWAL("")
	default:
		// A transaction wrote nothing if the count did not move.
		after, err := l.query(context.Background(), walRecords)
		if err != nil {
			after = ""
		}
		if after != "" && l.walBefore != "" {
			read, known = after == l.walBefore, true
			if !read {
				l.b.inv.sawWrite(l.b.tenant)
			}
		}
		l.keepWAL(after)
	}
	// After the count is read: dropping temporary tables writes WAL.
	clean := scrub
	if cfg.ReportSessionState {
		clean = sessionLeft + "; " + scrub
	}
	left, _, err := l.ends(context.Background(), clean)
	if err == nil && cfg.ReportSessionState {
		l.b.inv.leftBehind(l.b.tenant, left)
	}
	if err != nil {
		cfg.Logf("tenant %s: cannot clean the connection, closing it: %v", l.b.tenant, strings.TrimSpace(err.Error()))
		l.Link.ForceClose()
	}
	return l.finishAs(read, known, assumed)
}

// finish returns the connection and records the end of the transaction in the
// store; read and known say whether the transaction was seen to write nothing.
func (l *pinLink) finish(read, known bool) error { return l.finishAs(read, known, false) }

// finishAs is finish; assumed marks a transaction counted as a write without asking the cluster.
func (l *pinLink) finishAs(read, known, assumed bool) error {
	err := l.Link.Release()
	if l.returned != nil {
		l.back.Do(func() { close(l.returned) })
	}
	l.once.Do(func() {
		if l.free != nil {
			l.free()
		}
		kind := 1
		switch {
		case read:
			kind = 0
		case assumed:
			kind = 3
		case !known:
			kind = 2
		}
		l.b.inv.stats.txns[clusterIndex(l.owner)][kind].Add(1)
		l.record(read)
	})
	return err
}

// record ends the transaction in the store. A read leaves the pin as it was;
// anything else records the cluster's position, which is at or after the commit.
func (l *pinLink) record(read bool) {
	if read {
		l.b.finish(l.b.completeRead(l.tok))
		return
	}
	cfg := l.b.inv.cfg
	var lsn pin.LSN
	known := false
	l.b.finish(func(ctx context.Context) error {
		// A position read on a later attempt is still after the commit.
		if !known {
			v, err := cfg.LSN.CurrentLSN(ctx, l.owner)
			if err != nil {
				return fmt.Errorf("position on %s: %w", l.owner, err)
			}
			lsn, known = v, true
		}
		return cfg.Store.Complete(ctx, l.b.tenant, l.tok, lsn)
	})
}

func (b *pinBackend) completeRead(tok pin.Token) func(context.Context) error {
	return func(ctx context.Context) error { return b.inv.cfg.Store.CompleteRead(ctx, b.tenant, tok) }
}

// finish records the end of a transaction, in the background from the second
// attempt on. Until it succeeds the tenant stays pinned.
func (b *pinBackend) finish(end func(context.Context) error) {
	cfg := b.inv.cfg
	ctx, cancel := context.WithTimeout(context.Background(), cfg.RecordTimeout)
	defer cancel()
	err := end(ctx)
	if done(err) {
		if err != nil {
			cfg.Logf("tenant %s: %v", b.tenant, err)
		}
		return
	}
	cfg.Logf("tenant %s: recording end of transaction failed, pin stays, retrying: %v", b.tenant, err)
	b.inv.retry.add(cfg.RecordTimeout, end, func(err error) {
		if err != nil {
			cfg.Logf("tenant %s: giving up on recording end of transaction; the pin stays until the runner reaps this proxy: %v", b.tenant, err)
			return
		}
		cfg.Logf("tenant %s: end of transaction recorded after retrying", b.tenant)
	})
}

// throttle allows one event a second.
type throttle struct {
	mu   sync.Mutex
	last time.Time
}

func (t *throttle) allow(now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if now.Sub(t.last) < time.Second {
		return false
	}
	t.last = now
	return true
}
