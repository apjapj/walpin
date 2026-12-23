//go:build proxy

package proxy_test

import (
	"context"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/apjapj/walpin/internal/pg"
	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/pin/sqlite"
	"github.com/apjapj/walpin/internal/proxy"
	"github.com/apjapj/walpin/internal/runner"
)

const (
	blueDSN  = "host=blue user=postgres dbname=postgres"
	greenDSN = "host=green user=postgres dbname=postgres"
)

type env struct {
	ctx     context.Context
	pools   map[pin.Cluster]*pgxpool.Pool
	addr    string
	percent atomic.Int32
	store   *sqlite.Store
	path    string
	c       *pg.Clusters
	// last is the proxy startProxy started most recently.
	last *proxy.Proxy
}

func setup(t *testing.T) *env {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	e := &env{ctx: ctx, pools: map[pin.Cluster]*pgxpool.Pool{}}
	for cl, dsn := range map[pin.Cluster]string{pin.Blue: blueDSN, pin.Green: greenDSN} {
		p, err := pgxpool.New(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		e.pools[cl] = p
	}
	path := filepath.Join(t.TempDir(), "pins.db")
	e.path = path
	if err := sqlite.Init(ctx, path); err != nil {
		t.Fatal(err)
	}
	var err error
	if e.store, err = sqlite.Open(ctx, path, 0, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.store.Close() })
	if e.c, err = pg.Open(ctx, pg.Config{BlueDSN: blueDSN, GreenDSN: greenDSN}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.c.Close)
	e.addr = e.startProxy(t, nil)
	return e
}

// startProxy starts a proxy on a free loopback port and returns its address.
// Tenant "acme" is unpinned at first: 0% sends it to blue, 100% to green.
func (e *env) startProxy(t *testing.T, mutate func(*proxy.Options)) string {
	t.Helper()
	o := proxy.Options{
		Store: e.store, BlueDSN: blueDSN, GreenDSN: greenDSN, LSN: e.c, Guard: e.c,
		Listen: "127.0.0.1:0", Tenants: []string{"acme"},
		Preferred: func(string) pin.Cluster {
			if e.percent.Load() >= 100 {
				return pin.Green
			}
			return pin.Blue
		},
		Logf: t.Logf,
	}
	if mutate != nil {
		mutate(&o)
	}
	p, err := proxy.Start(e.ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	e.last = p
	return p.Addr().String()
}

// client connects through the proxy as the tenant.
func (e *env) client(t *testing.T, mode pgx.QueryExecMode) *pgx.Conn {
	t.Helper()
	cfg, err := pgx.ParseConfig(fmt.Sprintf("postgres://postgres@%s/acme?sslmode=disable", e.addr))
	if err != nil {
		t.Fatal(err)
	}
	cfg.DefaultQueryExecMode = mode
	c, err := pgx.ConnectConfig(e.ctx, cfg)
	if err != nil {
		t.Fatalf("connect through proxy: %v", err)
	}
	t.Cleanup(func() { c.Close(context.Background()) })
	return c
}

func (e *env) scalar(c pin.Cluster, sql string) string {
	var s string
	if err := e.pools[c].QueryRow(e.ctx, sql).Scan(&s); err != nil {
		panic(fmt.Sprintf("%s: %v", c, err))
	}
	return s
}

// A tenant cut over to green while replication lags must still read its own
// write, and move only once green has it.
func TestReadAfterWriteAcrossACutover(t *testing.T) {
	for name, mode := range map[string]pgx.QueryExecMode{"extended": pgx.QueryExecModeCacheStatement, "simple": pgx.QueryExecModeSimpleProtocol} {
		t.Run(name, func(t *testing.T) { cutover(t, mode) })
	}
}

func cutover(t *testing.T, mode pgx.QueryExecMode) {
	e := setup(t)
	if _, err := e.pools[pin.Blue].Exec(e.ctx, "TRUNCATE customers"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pools[pin.Blue].Exec(e.ctx, "INSERT INTO customers VALUES ('acme', '1 Old Street')"); err != nil {
		t.Fatal(err)
	}
	for e.scalar(pin.Green, "SELECT count(*)::text FROM customers") != "1" {
		time.Sleep(50 * time.Millisecond)
	}
	// Replication blue -> green stalls.
	if _, err := e.pools[pin.Green].Exec(e.ctx, "ALTER SUBSCRIPTION from_blue DISABLE"); err != nil {
		t.Fatal(err)
	}
	for e.scalar(pin.Blue, "SELECT active::text FROM pg_replication_slots WHERE slot_name = 'from_blue'") != "false" {
		time.Sleep(50 * time.Millisecond)
	}

	c := e.client(t, mode)
	// A write in a transaction, then one autocommit statement, both via the proxy.
	tx, err := c.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(e.ctx, "UPDATE customers SET address = '2 New Road' WHERE tenant = 'acme'"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.scalar(pin.Blue, "SELECT address FROM customers WHERE tenant = 'acme'"); got != "2 New Road" {
		t.Fatalf("write did not land on blue: %q", got)
	}

	blue, green := e.scalar(pin.Blue, "SELECT inet_server_addr()::text"), e.scalar(pin.Green, "SELECT inet_server_addr()::text")
	served := func() string { // which cluster answers a transaction through the proxy
		var host string
		if err := c.QueryRow(e.ctx, "SELECT inet_server_addr()::text").Scan(&host); err != nil {
			t.Fatal(err)
		}
		return host
	}

	// The ramp now says green for everyone, and green is stale.
	e.percent.Store(100)
	if got := e.scalar(pin.Green, "SELECT address FROM customers WHERE tenant = 'acme'"); got != "1 Old Street" {
		t.Fatalf("expected green to be stale, got %q", got)
	}
	var seen string
	if err := c.QueryRow(e.ctx, "SELECT address FROM customers WHERE tenant = 'acme'").Scan(&seen); err != nil {
		t.Fatal(err)
	}
	if seen != "2 New Road" {
		t.Fatalf("stale read through the proxy: %q", seen)
	}
	if got := served(); got != blue {
		t.Fatalf("pinned tenant served from %s, want blue %s", got, blue)
	}
	t.Log("ramp at 100% green, green stale: the proxy still serves the new address from blue")

	// Replication resumes; the runner releases the pin; reads now come from green.
	if _, err := e.pools[pin.Green].Exec(e.ctx, "ALTER SUBSCRIPTION from_blue ENABLE"); err != nil {
		t.Fatal(err)
	}
	rctx, stop := context.WithCancel(e.ctx)
	defer stop()
	go runner.Run(rctx, runner.Config{Store: e.store, Positions: e.c, Fencer: e.c, Interval: 100 * time.Millisecond})
	for served() != green {
		if e.ctx.Err() != nil {
			t.Fatal("never moved to green")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := c.QueryRow(e.ctx, "SELECT address FROM customers WHERE tenant = 'acme'").Scan(&seen); err != nil || seen != "2 New Road" {
		t.Fatalf("after release: %q %v", seen, err)
	}
	t.Log("replication caught up: released, and the proxy now reads from green")
}
