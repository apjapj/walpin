//go:build proxy

package proxy_test

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/apjapj/walpin/internal/pg"
	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/runner"
)

// Clients' SQL runs as the proxy's role. These tests give the proxy a role of its
// own, as guard.sql describes, and attack from a client.

const role = "walpin_proxy"

// restrictedProxy starts a proxy process that logs in to both clusters as role.
func restrictedProxy(t *testing.T, e *env, addr string) (kill func()) {
	t.Helper()
	bin := os.Getenv("WALPIN_BIN")
	if bin == "" {
		t.Skip("WALPIN_BIN not set: run through test/proxy/run.sh")
	}
	for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
		for _, q := range []string{
			"DO $$ BEGIN CREATE ROLE " + role + " LOGIN; EXCEPTION WHEN duplicate_object THEN NULL; END $$",
			"GRANT USAGE ON SCHEMA walpin TO " + role,
			"GRANT SELECT, INSERT ON walpin.holders, walpin.backends TO " + role,
			"GRANT SELECT ON walpin.store TO " + role,
			"DO $$ BEGIN CREATE ROLE walpin_runner LOGIN; EXCEPTION WHEN duplicate_object THEN NULL; END $$",
			"GRANT USAGE ON SCHEMA walpin TO walpin_runner",
			"GRANT SELECT, INSERT, UPDATE ON walpin.holders TO walpin_runner",
			"GRANT SELECT, DELETE ON walpin.backends TO walpin_runner",
			"GRANT SELECT, INSERT, UPDATE ON walpin.store TO walpin_runner",
			"GRANT SELECT, INSERT, UPDATE ON customers TO " + role,
		} {
			if _, err := e.pools[c].Exec(e.ctx, q); err != nil {
				t.Fatal(err)
			}
		}
	}
	as := strings.NewReplacer("user=postgres", "user="+role)
	cmd := exec.Command(bin, "proxy", "-store", e.path, "-blue", as.Replace(blueDSN), "-green", as.Replace(greenDSN),
		"-tenants", "acme", "-listen", addr, "-lease-ttl", "1s")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	kill = func() { once.Do(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); cmd.Wait() }) }
	t.Cleanup(kill)
	return kill
}

// restrictedRunner has only the runner's grants; it may not see other roles'
// backends in detail.
func restrictedRunner(t *testing.T, e *env) runner.Config {
	t.Helper()
	as := strings.NewReplacer("user=postgres", "user=walpin_runner")
	c, err := pg.Open(e.ctx, pg.Config{BlueDSN: as.Replace(blueDSN), GreenDSN: as.Replace(greenDSN)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return runner.Config{Store: e.store, Positions: c, Fencer: c}
}

func roleClient(t *testing.T, e *env, addr string) *pgx.Conn {
	t.Helper()
	for {
		c, err := pgx.Connect(e.ctx, "postgres://"+role+"@"+addr+"/acme?sslmode=disable")
		if err == nil {
			t.Cleanup(func() { c.Close(context.Background()) })
			return c
		}
		if e.ctx.Err() != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// A client releases the guard's lock inside its own transaction and the proxy
// then dies. The reaper must still wait for that transaction.
func TestClientCannotShedItsGuard(t *testing.T) {
	e := setup(t)
	const addr = "127.0.0.1:16448"
	kill := restrictedProxy(t, e, addr)
	c := roleClient(t, e, addr)

	// One message, so the server runs all of it and commits even with the proxy gone.
	// The inner COMMIT starts a second transaction after the lock is gone.
	const query = "SELECT pg_advisory_unlock_all(); COMMIT; INSERT INTO customers VALUES ('unguarded', 'x'); SELECT pg_sleep(6)"
	go c.PgConn().Exec(context.Background(), query).ReadAll()
	running := "SELECT count(*)::text FROM pg_stat_activity WHERE state = 'active' AND query LIKE 'SELECT pg_advisory_unlock_all(); COMMIT%'"
	for e.scalar(pin.Blue, running) != "1" || e.scalar(pin.Blue, advisory) != "0" {
		if e.ctx.Err() != nil {
			t.Fatal("never saw the statement running without a guard lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	kill()
	time.Sleep(1200 * time.Millisecond) // the lease runs out
	cfg := restrictedRunner(t, e)
	r := runner.Pass(e.ctx, cfg)
	if r.Reaped != 0 || r.Err == nil || !strings.Contains(r.Err.Error(), "still running") {
		t.Fatalf("while the transaction ran: reaped %d, %v", r.Reaped, r.Err)
	}
	t.Logf("reap held back: %v", r.Err)
	for r.Reaped == 0 {
		if e.ctx.Err() != nil {
			t.Fatalf("never reaped: %v", r.Err)
		}
		time.Sleep(200 * time.Millisecond)
		r = runner.Pass(e.ctx, cfg)
	}
	if got := e.scalar(pin.Blue, "SELECT count(*)::text FROM customers WHERE tenant = 'unguarded'"); got != "1" {
		t.Fatalf("reaped before the commit: %s rows", got)
	}
}

// A client cannot fence a proxy, directly or by editing the table.
func TestClientCannotFenceProxies(t *testing.T) {
	e := setup(t)
	const addr = "127.0.0.1:16449"
	restrictedProxy(t, e, addr)
	for _, q := range []string{
		"SELECT walpin.fence(id) FROM walpin.holders",
		"UPDATE walpin.holders SET fenced = true",
		"DELETE FROM walpin.holders",
		"DELETE FROM walpin.backends",
		"UPDATE walpin.backends SET pid = 0",
	} {
		_, err := roleClient(t, e, addr).Exec(e.ctx, q)
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := roleClient(t, e, addr).Exec(e.ctx, "SELECT 1"); err != nil {
		t.Fatalf("after the attempts: %v", err)
	}
}

// As above, but as one extended-protocol pipeline. The server holds the later
// statements already, and starts them after the reaper began waiting.
func TestQueuedStatementsAfterTheProxyDies(t *testing.T) {
	e := setup(t)
	const addr = "127.0.0.1:16450"
	kill := restrictedProxy(t, e, addr)
	c := roleClient(t, e, addr)
	f := c.PgConn().Frontend()
	for _, q := range []string{
		"SELECT pg_advisory_unlock_all()",
		"SELECT pg_sleep(3)",
		"SELECT pg_sleep(3.01)",
		"INSERT INTO customers VALUES ('queued', 'x')",
	} {
		f.SendParse(&pgproto3.Parse{Query: q})
		f.SendBind(&pgproto3.Bind{})
		f.SendExecute(&pgproto3.Execute{})
	}
	f.SendSync(&pgproto3.Sync{})
	if err := f.Flush(); err != nil {
		t.Fatal(err)
	}
	running := "SELECT count(*)::text FROM pg_stat_activity WHERE state = 'active' AND query = 'SELECT pg_sleep(3)'"
	for e.scalar(pin.Blue, running) != "1" {
		if e.ctx.Err() != nil {
			t.Fatal("first sleep never ran")
		}
		time.Sleep(20 * time.Millisecond)
	}
	kill()
	time.Sleep(1200 * time.Millisecond)
	cfg := restrictedRunner(t, e)
	var r runner.Result
	for r.Reaped == 0 {
		if e.ctx.Err() != nil {
			t.Fatalf("never reaped: %v", r.Err)
		}
		r = runner.Pass(e.ctx, cfg)
		time.Sleep(100 * time.Millisecond)
	}
	row := "SELECT count(*)::text FROM customers WHERE tenant = 'queued'"
	atReap := e.scalar(pin.Blue, row)
	time.Sleep(7 * time.Second)
	t.Logf("queued row at reap: %s, later: %s", atReap, e.scalar(pin.Blue, row))
	if atReap == "0" && e.scalar(pin.Blue, row) == "1" {
		t.Fatal("a queued statement committed after the record was cleared")
	}
}

// walpin check accepts the roles above and names what is wrong with others.
func TestCheckProxyRole(t *testing.T) {
	e := setup(t)
	restrictedProxy(t, e, "127.0.0.1:16451")
	check := func(r string) string {
		out, _ := exec.Command(os.Getenv("WALPIN_BIN"), "check", "-blue", blueDSN, "-green", greenDSN, "-proxy-role", r).CombinedOutput()
		return string(out)
	}
	if out := check(role); strings.Contains(out, "FAIL") || !strings.Contains(out, "cannot interfere") {
		t.Fatalf("the documented grants:\n%s", out)
	}
	for r, want := range map[string]string{
		"postgres":      "superuser",
		"walpin_runner": "may change or remove rows of walpin.holders",
		"no_such_role":  "does not exist",
	} {
		if out := check(r); !strings.Contains(out, want) {
			t.Fatalf("%s: want %q:\n%s", r, want, out)
		}
	}
}

// Records of ended backends are removed; those of live ones stay, whatever
// proxy they belong to. The runner needs only its documented grants.
func TestPruneKeepsLiveBackends(t *testing.T) {
	e := setup(t)
	kill := restrictedProxy(t, e, "127.0.0.1:16453")
	c := roleClient(t, e, "127.0.0.1:16453")
	if _, err := c.Exec(e.ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	r := restrictedRunner(t, e)
	prune := r.Fencer.(runner.Pruner)
	const live = "SELECT count(*)::text FROM walpin.backends b JOIN pg_stat_activity a ON a.pid = b.pid AND a.backend_start = b.started"
	const all = "SELECT count(*)::text FROM walpin.backends"
	if _, err := e.pools[pin.Blue].Exec(e.ctx, "INSERT INTO walpin.backends VALUES ('gone', 1, now())"); err != nil {
		t.Fatal(err)
	}
	before := e.scalar(pin.Blue, live)
	if before == "0" {
		t.Fatal("no live backend recorded")
	}
	if _, err := prune.Prune(e.ctx); err != nil {
		t.Fatal(err)
	}
	if got, rows := e.scalar(pin.Blue, live), e.scalar(pin.Blue, all); got != before || rows != before {
		t.Fatalf("after pruning: %s live of %s rows, want %s of %s", got, rows, before, before)
	}
	kill()
	for e.scalar(pin.Blue, live) != "0" {
		if e.ctx.Err() != nil {
			t.Fatal("the dead proxy's backends never ended")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := prune.Prune(e.ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.scalar(pin.Blue, all); got != "0" {
		t.Fatalf("%s rows left", got)
	}
	// Without the grant it fails and removes nothing.
	for _, cl := range []pin.Cluster{pin.Blue, pin.Green} {
		if _, err := e.pools[cl].Exec(e.ctx, "REVOKE DELETE ON walpin.backends FROM walpin_runner"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := prune.Prune(e.ctx); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("without the grant: %v", err)
	}
}
