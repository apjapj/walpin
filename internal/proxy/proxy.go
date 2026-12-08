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
	// RecordTimeout bounds recording a transaction's end position and entering
	// or leaving the guard. Default 5s.
	RecordTimeout time.Duration
	// Holder is this proxy's identity, as registered on both clusters. It is
	// quoted into SQL, so it must be letters and digits only.
	Holder pin.HolderID
	// Refused is called when a cluster says the holder is fenced or not
	// registered. It may be called more than once, and from any session.
	Refused func(cluster pin.Cluster)
	// Stale is called when a cluster says the pin store that recorded a
	// transaction is out of date. It may be called more than once.
	Stale func(cluster pin.Cluster)
}

// Inventory implements server.Inventory: one logical database per tenant.
type Inventory struct {
	cfg     Config
	tenants map[string]bool
	stats   stats
	retry   *retrier
	// What has been logged already, see onceLog.
	atLoginLog, sessionLog onceLog
}

// Close makes a last attempt to record transactions that are still pending.
// Call it once no sessions remain, and before closing the store.
func (i *Inventory) Close() { i.retry.close() }

// stats counts what the proxy did since it started.
type stats struct {
	// txns[cluster][kind]: kind 0 read, 1 write, 2 unknown (counted as a write).
	txns        [2][3]atomic.Uint64
	beginErrors atomic.Uint64
	// refusedLogins counts logins turned away for their settings; ignored
	// counts settings a client asked for and did not get, at login or later.
	refusedLogins atomic.Uint64
	ignored       [2]atomic.Uint64
}

func clusterIndex(c pin.Cluster) int {
	if c == pin.Green {
		return 1
	}
	return 0
}

// WriteMetrics writes the proxy's counters in the Prometheus text format.
func (i *Inventory) WriteMetrics(w io.Writer) {
	fmt.Fprintln(w, "# HELP walpin_proxy_transactions_total Transactions run through the proxy, by cluster and kind. Unknown ones are treated as writes.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_transactions_total counter")
	for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
		for k, name := range []string{"read", "write", "unknown"} {
			fmt.Fprintf(w, "walpin_proxy_transactions_total{cluster=%q,kind=%q} %d\n", c, name, i.stats.txns[clusterIndex(c)][k].Load())
		}
	}
	fmt.Fprintln(w, "# HELP walpin_proxy_begin_errors_total Transactions refused because a pin or connection could not be taken.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_begin_errors_total counter")
	fmt.Fprintf(w, "walpin_proxy_begin_errors_total %d\n", i.stats.beginErrors.Load())
	fmt.Fprintln(w, "# HELP walpin_proxy_refused_logins_total Logins refused for asking for settings the proxy cannot apply.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_refused_logins_total counter")
	fmt.Fprintf(w, "walpin_proxy_refused_logins_total %d\n", i.stats.refusedLogins.Load())
	fmt.Fprintln(w, "# HELP walpin_proxy_ignored_settings_total Client settings that did not take effect, by when they were made.")
	fmt.Fprintln(w, "# TYPE walpin_proxy_ignored_settings_total counter")
	fmt.Fprintf(w, "walpin_proxy_ignored_settings_total{when=\"login\"} %d\n", i.stats.ignored[atLogin].Load())
	fmt.Fprintf(w, "walpin_proxy_ignored_settings_total{when=\"session\"} %d\n", i.stats.ignored[inSession].Load())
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
	i := &Inventory{cfg: cfg, tenants: map[string]bool{}, retry: newRetrier(), atLoginLog: onceLog{limit: 100}}
	for _, t := range cfg.Tenants {
		i.tenants[t] = true
	}
	return i, nil
}

// GetLogicalDatabase accepts exactly the configured tenants.
func (i *Inventory) GetLogicalDatabase(name string) (topology.LogicalDatabase, bool) {
	if !i.tenants[name] {
		return topology.LogicalDatabase{}, false
	}
	return topology.LogicalDatabase{Cluster: name}, true
}

// GetBackend returns the backend of one tenant. The cluster name is the tenant.
func (i *Inventory) GetBackend(tenant string) (server.Backend, bool) {
	if !i.tenants[tenant] {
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

// Acquire is called when a client transaction starts. It takes the pin, so the
// transaction runs on the cluster that owns the tenant.
func (b *pinBackend) Acquire(ctx context.Context, req session.LinkRequest) (link.Link, error) {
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
		b.inv.stats.beginErrors.Add(1)
		return nil, fmt.Errorf("tenant %q: %w", b.tenant, err)
	}
	inner := cfg.Blue
	if owner == pin.Green {
		inner = cfg.Green
	}
	l, err := inner.Acquire(ctx, req)
	if err != nil {
		b.inv.stats.beginErrors.Add(1)
		// Nothing ran, so nothing was written.
		b.finish(b.completeRead(tok))
		return nil, fmt.Errorf("tenant %q on %s: %w", b.tenant, owner, err)
	}
	pl := &pinLink{Link: l, b: b, owner: owner, tok: tok, epoch: epoch}
	// The guard: while this connection is checked out the cluster knows a live
	// holder is using it, so a fence waits for it, and a fenced holder is
	// refused before it runs anything.
	// The flush makes the connection's WAL count current for the next statement.
	if err := pl.sql(ctx, "SELECT pg_stat_force_next_flush(), "+enterCall(cfg.Holder, epoch)); err != nil {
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
		return nil, fmt.Errorf("tenant %q on %s: guard: %w", b.tenant, owner, err)
	}
	pl.entered = true
	// Where the connection's WAL count stands before the client's transaction.
	// If it cannot be read, the transaction will count as a write.
	if n, err := pl.query(ctx, walRecords); err == nil {
		pl.walBefore = n
	}
	return pl, nil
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
	// walBefore is the connection's count of WAL records when it was checked
	// out, or empty if unknown.
	walBefore string
}

// walRecords reads how many WAL records this connection's backend has written.
// It is only current after a statement that ran pg_stat_force_next_flush. It
// needs PostgreSQL 18; on an older server the query fails and every transaction
// counts as a write.
const walRecords = "SELECT wal_records FROM pg_stat_get_backend_wal(pg_backend_pid())"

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

// Release returns the connection, then records the cluster's WAL position,
// which is at or after the transaction's commit. If the position cannot be
// read or stored the in-flight record stays, so the tenant stays pinned.
func (l *pinLink) Release() error {
	cfg := l.b.inv.cfg
	read, known := false, false
	if l.entered {
		// Only an idle connection can be asked to leave. Any other is reset or
		// closed by Release, and the cluster drops the lock when that is done
		// or the backend ends.
		if l.Link.Idle() {
			// The flush makes the connection's WAL count current for the
			// next statement.
			if err := l.sql(context.Background(), "SELECT pg_stat_force_next_flush(), "+leaveCall(cfg.Holder, l.epoch)); err != nil {
				cfg.Logf("tenant %s: leave failed, closing the connection: %v", l.b.tenant, strings.TrimSpace(err.Error()))
				l.Link.ForceClose()
			} else {
				if l.walBefore != "" {
					// A transaction wrote nothing if the count did not move.
					if after, err := l.query(context.Background(), walRecords); err == nil {
						read, known = after == l.walBefore, true
					}
				}
				// After the count is read: dropping temporary tables writes WAL.
				// The watched settings are read before and after the reset, in
				// the same message, to report what the client had changed.
				if before, after, err := l.ends(context.Background(), watchedValues+"; "+scrub+"; "+watchedValues); err != nil {
					cfg.Logf("tenant %s: cannot clean the connection, closing it: %v", l.b.tenant, strings.TrimSpace(err.Error()))
					l.Link.ForceClose()
				} else {
					for _, name := range changed(before, after) {
						l.b.inv.ignored(inSession, l.b.tenant, name, "was set for the session and has been reset; set it inside each transaction")
					}
				}
			}
		}
	}
	err := l.Link.Release()
	l.once.Do(func() {
		kind := 1
		switch {
		case read:
			kind = 0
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
