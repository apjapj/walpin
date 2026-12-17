//go:build proxy

package proxy_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/router"
)

// Chaos tests: run through test/chaos/run.sh. They take longer than the others.

// proc is a walpin process started by a test.
type proc struct {
	cmd *exec.Cmd
	mu  sync.Mutex
	out strings.Builder
}

func (p *proc) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.Write(b)
}

func (p *proc) log() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.String()
}

func (p *proc) waitLog(t *testing.T, ctx context.Context, want string) {
	t.Helper()
	for !strings.Contains(p.log(), want) {
		if ctx.Err() != nil {
			t.Fatalf("never logged %q:\n%s", want, p.log())
		}
		time.Sleep(30 * time.Millisecond)
	}
}

func start(t *testing.T, args ...string) *proc {
	t.Helper()
	bin := os.Getenv("WALPIN_BIN")
	if bin == "" {
		t.Skip("WALPIN_BIN not set: run through test/chaos/run.sh")
	}
	p := &proc{cmd: exec.Command(bin, args...)}
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	p.cmd.Stdout, p.cmd.Stderr = p, p
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL); p.cmd.Wait() })
	return p
}

func connectWhenUp(t *testing.T, e *env, addr, tenant string) *pgx.Conn {
	t.Helper()
	for {
		c, err := pgx.Connect(e.ctx, fmt.Sprintf("postgres://postgres@%s/%s?sslmode=disable", addr, tenant))
		if err == nil {
			t.Cleanup(func() { c.Close(context.Background()) })
			return c
		}
		if e.ctx.Err() != nil {
			t.Fatalf("%s never accepted: %v", addr, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// quiet waits until the proxy has recorded the end of every transaction: it
// answers the client first and finishes in the background.
func (e *env) quiet(t *testing.T) {
	t.Helper()
	for {
		snap, err := e.store.Snapshot(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		busy := 0
		for _, p := range snap.Pins {
			busy += p.InFlight
		}
		if busy == 0 {
			return
		}
		if e.ctx.Err() != nil {
			t.Fatalf("%d transactions never recorded as ended", busy)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// stallReplication stops one direction: "green" stops blue's changes reaching
// green. resume undoes it.
func (e *env) stall(t *testing.T, subscriber pin.Cluster, sub string) (resume func()) {
	t.Helper()
	if _, err := e.pools[subscriber].Exec(e.ctx, "ALTER SUBSCRIPTION "+sub+" DISABLE"); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := e.pools[subscriber].Exec(e.ctx, "ALTER SUBSCRIPTION "+sub+" ENABLE"); err != nil {
			t.Error(err)
		}
	}
}

// target is where a worker sends its statements.
type target interface {
	write(ctx context.Context, tenant string, v int) error
	read(ctx context.Context, tenant string) (v int, host string, err error)
}

// viaProxy sends everything through one connection per tenant.
type viaProxy struct{ conns map[string]*pgx.Conn }

func (p viaProxy) write(ctx context.Context, tenant string, v int) error {
	_, err := p.conns[tenant].Exec(ctx, "INSERT INTO customers VALUES ($1, $2) ON CONFLICT (tenant) DO UPDATE SET address = excluded.address", tenant, strconv.Itoa(v))
	return err
}

func (p viaProxy) read(ctx context.Context, tenant string) (int, string, error) {
	var s, host string
	if err := p.conns[tenant].QueryRow(ctx, "SELECT address, inet_server_addr()::text FROM customers WHERE tenant = $1", tenant).Scan(&s, &host); err != nil {
		return 0, "", err
	}
	v, err := strconv.Atoi(s)
	return v, host, err
}

// direct is the control: the same ramp, but no pins. A tenant goes wherever the
// ramp says at that moment.
type direct struct {
	conns   map[pin.Cluster]map[string]*pgx.Conn
	percent *atomic.Int32
	hosts   map[pin.Cluster]string
}

func (d direct) cluster(tenant string) pin.Cluster {
	return router.Preferred("chaos", tenant, int(d.percent.Load()))
}

func (d direct) write(ctx context.Context, tenant string, v int) error {
	_, err := d.conns[d.cluster(tenant)][tenant].Exec(ctx, "INSERT INTO customers VALUES ($1, $2) ON CONFLICT (tenant) DO UPDATE SET address = excluded.address", tenant, strconv.Itoa(v))
	return err
}

func (d direct) read(ctx context.Context, tenant string) (int, string, error) {
	cl := d.cluster(tenant)
	var s string
	if err := d.conns[cl][tenant].QueryRow(ctx, "SELECT address FROM customers WHERE tenant = $1", tenant).Scan(&s); err != nil {
		return 0, "", err
	}
	v, err := strconv.Atoi(s)
	return v, d.hosts[cl], err
}

type outcome struct {
	writes, reads, stale, errors int64
	hosts                        sync.Map
	last                         sync.Map // tenant -> last value written
	lastHost                     sync.Map // tenant -> where its last read ran
	firstErr, firstStale         atomic.Value
}

// work has one worker per tenant write a rising number, then read it back at
// once, until stop is closed. A read of anything older than the last write is a
// stale read.
func work(ctx context.Context, tenants []string, tg target, pause time.Duration, stop <-chan struct{}) *outcome {
	o := &outcome{}
	var wg sync.WaitGroup
	for _, tn := range tenants {
		wg.Add(1)
		go func(tenant string) {
			defer wg.Done()
			for v := 1; ; v++ {
				select {
				case <-stop:
					return
				default:
				}
				if err := tg.write(ctx, tenant, v); err != nil {
					atomic.AddInt64(&o.errors, 1)
					o.firstErr.CompareAndSwap(nil, fmt.Sprintf("%s write %d: %v", tenant, v, err))
					return
				}
				atomic.AddInt64(&o.writes, 1)
				o.last.Store(tenant, v)
				got, host, err := tg.read(ctx, tenant)
				if err != nil {
					atomic.AddInt64(&o.errors, 1)
					o.firstErr.CompareAndSwap(nil, fmt.Sprintf("%s read after %d: %v", tenant, v, err))
					return
				}
				atomic.AddInt64(&o.reads, 1)
				o.hosts.Store(host, true)
				o.lastHost.Store(tenant, host)
				if got < v {
					atomic.AddInt64(&o.stale, 1)
					o.firstStale.CompareAndSwap(nil, fmt.Sprintf("%s wrote %d, read %d from %s", tenant, v, got, host))
				}
				time.Sleep(pause) // a tenant that never pauses would never move: see docs/proxy.md
			}
		}(tn)
	}
	// work returns once the workers have all stopped.
	wg.Wait()
	return o
}

func tenantNames(prefix string, n int) []string {
	var out []string
	for i := 1; i <= n; i++ {
		out = append(out, fmt.Sprintf("%s%d", prefix, i))
	}
	return out
}

func (e *env) seed(t *testing.T, tenants []string) {
	t.Helper()
	for _, tn := range tenants {
		if _, err := e.pools[pin.Blue].Exec(e.ctx, "INSERT INTO customers VALUES ($1, '0') ON CONFLICT (tenant) DO UPDATE SET address = '0'", tn); err != nil {
			t.Fatal(err)
		}
	}
	for _, tn := range tenants {
		for e.scalar(pin.Green, "SELECT count(*)::text FROM customers WHERE tenant = '"+tn+"'") != "1" {
			time.Sleep(30 * time.Millisecond)
		}
	}
}

// schedule runs the migration: the ramp climbs from 0 to 100 and goes back to 0
// while each direction of replication stalls in turn.
func (e *env) schedule(t *testing.T, setRamp func(int), done chan<- struct{}) {
	defer close(done)
	sleep := func(d time.Duration) { time.Sleep(d) }
	sleep(time.Second)
	resume := e.stall(t, pin.Green, "from_blue") // blue's changes stop reaching green
	sleep(500 * time.Millisecond)
	setRamp(50)
	sleep(1500 * time.Millisecond)
	setRamp(100) // while green is behind
	sleep(500 * time.Millisecond)
	resume()
	sleep(3 * time.Second)
	resume = e.stall(t, pin.Blue, "from_green") // now green's changes stop reaching blue
	sleep(500 * time.Millisecond)
	setRamp(0) // roll back while blue is behind
	sleep(2000 * time.Millisecond)
	resume()
	sleep(2 * time.Second)
}

// converged waits until both clusters hold the same rows for the tenants.
func (e *env) converged(t *testing.T, tenants []string, want func(string) int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		bad := ""
		for _, tn := range tenants {
			b := e.scalar(pin.Blue, "SELECT coalesce((SELECT address FROM customers WHERE tenant = '"+tn+"'), '')")
			g := e.scalar(pin.Green, "SELECT coalesce((SELECT address FROM customers WHERE tenant = '"+tn+"'), '')")
			if w := strconv.Itoa(want(tn)); b != w || g != w {
				bad = fmt.Sprintf("%s: blue %q green %q want %q", tn, b, g, w)
				break
			}
		}
		if bad == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("clusters never converged on the last writes: %s", bad)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestChaosMigrationUnderLoad runs a whole migration, forwards and back, while
// replication stalls in each direction. Every tenant writes and reads back
// continuously. With walpin, no read is stale, nothing errors, and the clusters
// end up identical. The control run does the same without pins and must go
// wrong, or the test proves nothing.
func TestChaosMigrationUnderLoad(t *testing.T) {
	e := setup(t)
	tenants := tenantNames("m", 8)
	e.seed(t, tenants)

	t.Run("control without pins", func(t *testing.T) {
		ctrl := tenantNames("c", 8)
		e.seed(t, ctrl)
		d := direct{conns: map[pin.Cluster]map[string]*pgx.Conn{pin.Blue: {}, pin.Green: {}}, percent: &atomic.Int32{},
			hosts: map[pin.Cluster]string{pin.Blue: "blue", pin.Green: "green"}}
		for cl, dsn := range map[pin.Cluster]string{pin.Blue: blueDSN, pin.Green: greenDSN} {
			for _, tn := range ctrl {
				c, err := pgx.Connect(e.ctx, dsn)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { c.Close(context.Background()) })
				d.conns[cl][tn] = c
			}
		}
		stop, done := make(chan struct{}), make(chan struct{})
		go e.schedule(t, func(p int) { d.percent.Store(int32(p)) }, done)
		go func() { <-done; close(stop) }()
		o := work(e.ctx, ctrl, d, 3*time.Millisecond, stop)
		t.Logf("control: %d writes, %d reads, %d stale, %d errors", o.writes, o.reads, o.stale, o.errors)
		if o.stale == 0 {
			t.Fatal("the control saw no stale read: the stall is too weak to prove anything")
		}
		t.Logf("without pins: %v", o.firstStale.Load())
	})
	// Let the control's writes settle so that replication is quiet.
	time.Sleep(time.Second)

	dir := t.TempDir()
	rampFile := filepath.Join(dir, "ramp")
	if err := os.WriteFile(rampFile, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const addr = "127.0.0.1:16440"
	px := start(t, "proxy", "-store", e.path, "-blue", blueDSN, "-green", greenDSN, "-tenants", strings.Join(tenants, ","),
		"-listen", addr, "-percent-file", rampFile, "-migration-id", "chaos", "-lease-ttl", "5s")
	// Draining is on so that the move does not depend on a tenant happening to be
	// quiet; it is also one more thing that has to survive the stalls.
	rn := start(t, "run", "-store", e.path, "-blue", blueDSN, "-green", greenDSN, "-interval", "100ms",
		"-drain-after", "700ms", "-drain-timeout", "3s", "-drain-max", "2", "-percent-file", rampFile, "-migration-id", "chaos")
	vp := viaProxy{conns: map[string]*pgx.Conn{}}
	for _, tn := range tenants {
		vp.conns[tn] = connectWhenUp(t, e, addr, tn)
	}
	var hup atomic.Int32
	setRamp := func(p int) {
		if err := os.WriteFile(rampFile, []byte(strconv.Itoa(p)+"\n"), 0o600); err != nil {
			t.Error(err)
		}
		n := hup.Add(1)
		if err := px.cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Error(err)
		}
		_ = n
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go e.schedule(t, setRamp, done)
	go func() { <-done; close(stop) }()
	o := work(e.ctx, tenants, vp, 60*time.Millisecond, stop)
	t.Logf("with pins: %d writes, %d reads, %d stale, %d errors", o.writes, o.reads, o.stale, o.errors)
	if o.errors != 0 {
		t.Fatalf("errors: %v\nproxy log:\n%s", o.firstErr.Load(), px.log())
	}
	if o.stale != 0 {
		t.Fatalf("%d stale reads, first: %v", o.stale, o.firstStale.Load())
	}
	seen := 0
	o.hosts.Range(func(_, _ any) bool { seen++; return true })
	if seen != 2 {
		t.Fatalf("reads came from %d cluster(s): the migration did not move anything", seen)
	}
	e.converged(t, tenants, func(tn string) int { v, _ := o.last.Load(tn); return v.(int) })
	t.Logf("runner: %d drains finished, %d lines mention a failed drain", strings.Count(rn.log(), "drained "), strings.Count(rn.log(), "drain of"))
	t.Logf("no stale read across a 0 -> 100 -> 0 ramp with a stall in each direction; clusters converged")
}

// TestChaosTwoProxiesDisagree has two proxies with different ramps, as when
// hosts pick up a new percentage at different moments. The first transaction
// for a tenant pins it, and the other proxy must follow the pin.
func TestChaosTwoProxiesDisagree(t *testing.T) {
	e := setup(t)
	files := map[string]string{}
	for name, p := range map[string]string{"a": "0", "b": "100"} {
		f := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(f, []byte(p+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		files[name] = f
	}
	tenants := tenantNames("x", 60)
	args := func(name, addr string) []string {
		return []string{"proxy", "-store", e.path, "-blue", blueDSN, "-green", greenDSN, "-tenants", strings.Join(tenants, ","),
			"-listen", addr, "-percent-file", files[name], "-migration-id", "chaos"}
	}
	start(t, args("a", "127.0.0.1:16441")...)
	start(t, args("b", "127.0.0.1:16442")...)
	conns := map[string][2]*pgx.Conn{}
	for _, tn := range tenants {
		conns[tn] = [2]*pgx.Conn{connectWhenUp(t, e, "127.0.0.1:16441", tn), connectWhenUp(t, e, "127.0.0.1:16442", tn)}
	}
	// Replication stays stalled both ways, so each cluster holds only what was
	// written to it.
	defer e.stall(t, pin.Green, "from_blue")()
	defer e.stall(t, pin.Blue, "from_green")()

	insert := func(tn string, side int) {
		if _, err := conns[tn][side].Exec(e.ctx, "INSERT INTO customers VALUES ($1, $2) ON CONFLICT (tenant) DO UPDATE SET address = excluded.address", tn, strconv.Itoa(side)); err != nil {
			t.Errorf("%s via proxy %d: %v", tn, side, err)
		}
	}
	// The first writer decides: proxy a (0%) first puts a tenant on blue, proxy b
	// (100%) first puts it on green, and the other proxy then follows the pin.
	for _, tn := range tenants[:10] {
		insert(tn, 0)
		insert(tn, 1)
	}
	for _, tn := range tenants[10:20] {
		insert(tn, 1)
		insert(tn, 0)
	}
	// For the rest, both proxies race to write each fresh tenant first.
	var wg sync.WaitGroup
	for _, tn := range tenants[20:] {
		gate := make(chan struct{})
		for side := 0; side < 2; side++ {
			wg.Add(1)
			go func(tn string, side int) { defer wg.Done(); <-gate; insert(tn, side) }(tn, side)
		}
		close(gate)
	}
	wg.Wait()
	where := func(tn string) string {
		b := e.scalar(pin.Blue, "SELECT count(*)::text FROM customers WHERE tenant = '"+tn+"'") == "1"
		g := e.scalar(pin.Green, "SELECT count(*)::text FROM customers WHERE tenant = '"+tn+"'") == "1"
		switch {
		case b && g:
			return "both"
		case b:
			return "blue"
		case g:
			return "green"
		}
		return "nowhere"
	}
	for _, tn := range tenants[:10] {
		if got := where(tn); got != "blue" {
			t.Errorf("%s: proxy a (0%%) wrote first, expected blue, got %s", tn, got)
		}
	}
	for _, tn := range tenants[10:20] {
		if got := where(tn); got != "green" {
			t.Errorf("%s: proxy b (100%%) wrote first, expected green, got %s", tn, got)
		}
	}
	onBlue, onGreen := 0, 0
	for _, tn := range tenants[20:] {
		switch got := where(tn); got {
		case "blue":
			onBlue++
		case "green":
			onGreen++
		default:
			t.Errorf("%s was written %s: the pin did not decide", tn, got)
		}
	}
	t.Logf("%d tenants raced by a 0%% and a 100%% proxy: %d pinned on blue, %d on green, none on both", len(tenants[20:]), onBlue, onGreen)

	// The other proxy reads what the first wrote, from the same cluster.
	for _, tn := range tenants {
		var a, b string
		var ha, hb string
		if err := conns[tn][0].QueryRow(e.ctx, "SELECT address, inet_server_addr()::text FROM customers WHERE tenant = $1", tn).Scan(&a, &ha); err != nil {
			t.Fatal(err)
		}
		if err := conns[tn][1].QueryRow(e.ctx, "SELECT address, inet_server_addr()::text FROM customers WHERE tenant = $1", tn).Scan(&b, &hb); err != nil {
			t.Fatal(err)
		}
		if ha != hb || a != b {
			t.Fatalf("%s: proxy a read %q from %s, proxy b read %q from %s", tn, a, ha, b, hb)
		}
	}
}

// TestChaosBusyTenantsMove has tenants that never pause, so an ordinary release
// never finds a quiet moment. Without draining they stay where they are after
// the ramp moves; with it, the runner holds each one briefly and moves it, with
// no stale read and no error.
func TestChaosBusyTenantsMove(t *testing.T) {
	for _, drain := range []bool{false, true} {
		name := map[bool]string{false: "without draining", true: "with draining"}[drain]
		t.Run(name, func(t *testing.T) { busyTenants(t, drain) })
	}
}

func busyTenants(t *testing.T, drain bool) {
	e := setup(t)
	tenants := tenantNames("b", 6)
	e.seed(t, tenants)
	rampFile := filepath.Join(t.TempDir(), "ramp")
	if err := os.WriteFile(rampFile, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const addr = "127.0.0.1:16443"
	px := start(t, "proxy", "-store", e.path, "-blue", blueDSN, "-green", greenDSN, "-tenants", strings.Join(tenants, ","),
		"-listen", addr, "-percent-file", rampFile, "-migration-id", "chaos", "-lease-ttl", "5s")
	runArgs := []string{"run", "-store", e.path, "-blue", blueDSN, "-green", greenDSN, "-interval", "100ms"}
	if drain {
		runArgs = append(runArgs, "-drain-after", "1s", "-drain-timeout", "5s", "-drain-max", "2",
			"-percent-file", rampFile, "-migration-id", "chaos")
	}
	rn := start(t, runArgs...)
	vp := viaProxy{conns: map[string]*pgx.Conn{}}
	for _, tn := range tenants {
		vp.conns[tn] = connectWhenUp(t, e, addr, tn)
	}
	blue, green := e.scalar(pin.Blue, "SELECT inet_server_addr()::text"), e.scalar(pin.Green, "SELECT inet_server_addr()::text")

	stop := make(chan struct{})
	var o *outcome
	finished := make(chan struct{})
	go func() { o = work(e.ctx, tenants, vp, 3*time.Millisecond, stop); close(finished) }()
	time.Sleep(2 * time.Second)
	if err := os.WriteFile(rampFile, []byte("100\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	px.cmd.Process.Signal(syscall.SIGHUP)
	// Wait until every tenant reads from green, or give up.
	deadline := time.After(20 * time.Second)
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
wait:
	for {
		select {
		case <-deadline:
			break wait
		case <-tick.C:
			if drain && strings.Count(rn.log(), "drained ") >= len(tenants) {
				break wait
			}
		}
	}
	close(stop)
	<-finished
	moved := 0
	for _, tn := range tenants {
		if h, _ := o.lastHost.Load(tn); h == green {
			moved++
		}
	}
	t.Logf("%d writes: %d stale, %d errors; %d of %d tenants ended on green (blue is %s)", o.writes, o.stale, o.errors, moved, len(tenants), blue)
	if o.errors != 0 {
		t.Fatalf("errors: %v\nproxy:\n%s\nrunner:\n%s", o.firstErr.Load(), px.log(), rn.log())
	}
	if o.stale != 0 {
		t.Fatalf("%d stale reads, first: %v", o.stale, o.firstStale.Load())
	}
	if drain {
		if moved != len(tenants) {
			t.Fatalf("only %d of %d busy tenants moved\nrunner:\n%s", moved, len(tenants), rn.log())
		}
		e.converged(t, tenants, func(tn string) int { v, _ := o.last.Load(tn); return v.(int) })
	} else if moved == len(tenants) {
		// A control, not a correctness check: on a fast machine the workload can
		// leave gaps long enough for every tenant to move. The writes above were
		// still checked; only the contrast with draining is lost.
		t.Skip("every busy tenant moved without draining: the workload was not busy enough to show the problem here")
	}
}
