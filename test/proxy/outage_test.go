//go:build proxy

package proxy_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/apjapj/walpin/internal/proxy"
)

// TestStoreOutage (T1.9): clients keep running while the PostgreSQL pin store
// goes away for a while and comes back, as in a failover. For each outage length
// and -begin-wait it counts the transactions, the errors and the client sessions
// the proxy ended. The outage is a refused connection (new connections to the
// store's database are refused and the open ones terminated), which is what a
// failed primary looks like until a standby is promoted.
//
// Run it through test/proxy/run.sh with WALPIN_RUN=TestStoreOutage. It takes
// a few minutes, and the results are in the log. WALPIN_OUTAGE_LENS and
// WALPIN_OUTAGE_WAITS (comma-separated durations) choose what is measured.
func TestStoreOutage(t *testing.T) {
	bin, base := os.Getenv("WALPIN_BIN"), os.Getenv("WALPIN_TEST_STORE_DSN")
	if bin == "" || base == "" || os.Getenv("WALPIN_OUTAGE") == "" {
		t.Skip("set WALPIN_OUTAGE=1 and run through test/proxy/run.sh")
	}
	setup(t) // the clusters, and the guard installed
	// The matrix takes longer than the two minutes setup allows a test.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	t.Cleanup(cancel)
	admin := func(sql string) {
		t.Helper()
		if out, err := exec.Command("psql", base, "-XqtA", "-v", "ON_ERROR_STOP=1", "-c", sql).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", sql, err, out)
		}
	}
	db := "outage_" + strings.ToLower(rand.Text())
	admin("CREATE DATABASE " + db)
	t.Cleanup(func() { admin("DROP DATABASE " + db + " WITH (FORCE)") })
	t.Setenv("WALPIN_STORE_DSN", base+" dbname="+db)
	if out, err := exec.Command(bin, "init").CombinedOutput(); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	// In "hang" mode the proxy reaches the store through a forwarder that can
	// stop answering without closing anything, as a store that is frozen or cut
	// off by the network does: every attempt then waits for -store-timeout.
	mode := os.Getenv("WALPIN_OUTAGE_MODE")
	if mode == "" {
		mode = "refuse"
	}
	var hang *hangProxy
	if mode == "hang" {
		hang = newHangProxy(t, storeAddr(base))
		t.Setenv("WALPIN_STORE_DSN", fmt.Sprintf("host=127.0.0.1 port=%d user=postgres dbname=%s", hang.port(), db))
	}
	outage := func(d time.Duration) {
		if hang != nil {
			hang.set(true)
			time.Sleep(d)
			hang.set(false)
			return
		}
		admin("ALTER DATABASE " + db + " ALLOW_CONNECTIONS false")
		admin("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '" + db + "'")
		time.Sleep(d)
		admin("ALTER DATABASE " + db + " ALLOW_CONNECTIONS true")
	}

	type result struct {
		ok, lost, retryable, other int
		slowest                    time.Duration
		waitMax                    float64 // the proxy's own longest wait, seconds
		log                        string
	}
	run := func(n int, outageLen, wait time.Duration) result {
		addr := fmt.Sprintf("127.0.0.1:%d", 16470+n)
		p := start(t, "proxy", "-listen", addr, "-percent", "0", "-blue", blueDSN, "-green", greenDSN, "-tenants", "acme",
			"-begin-wait", wait.String(), "-metrics-listen", fmt.Sprintf("127.0.0.1:%d", 16570+n))
		defer func() { syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL); p.cmd.Wait() }()
		p.waitLog(t, ctx, "proxy listening")

		var mu sync.Mutex
		var r result
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for c := 0; c < 4; c++ {
			wg.Add(1)
			go func(c int) {
				defer wg.Done()
				var conn *pgx.Conn
				for i := 0; ; i++ {
					select {
					case <-stop:
						if conn != nil {
							conn.Close(context.Background())
						}
						return
					default:
					}
					if conn == nil || conn.IsClosed() {
						cc, err := pgx.Connect(ctx, "postgres://postgres@"+addr+"/acme?sslmode=disable")
						if err != nil {
							time.Sleep(100 * time.Millisecond)
							continue
						}
						conn = cc
					}
					began := time.Now()
					_, err := conn.Exec(ctx, "INSERT INTO customers VALUES ($1, 'x') ON CONFLICT (tenant) DO UPDATE SET address = excluded.address",
						fmt.Sprintf("outage-%d-%d", n, c))
					d := time.Since(began)
					mu.Lock()
					r.slowest = max(r.slowest, d)
					var pe *pgconn.PgError
					switch {
					case err == nil:
						r.ok++
					case errors.As(err, &pe) && pe.Code == "40001":
						r.retryable++
					default:
						r.other++
					}
					if err != nil && conn.IsClosed() {
						r.lost++
					}
					mu.Unlock()
					time.Sleep(20 * time.Millisecond)
				}
			}(c)
		}
		time.Sleep(2 * time.Second)
		outage(outageLen)
		time.Sleep(4 * time.Second)
		close(stop)
		wg.Wait()
		if resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/metrics", 16570+n)); err == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			for _, l := range strings.Split(string(b), "\n") {
				if v, ok := strings.CutPrefix(l, "walpin_proxy_begin_wait_max_seconds "); ok {
					fmt.Sscan(v, &r.waitMax)
				}
			}
		}
		r.log = p.log()
		return r
	}

	t.Logf("store outage mode: %s", mode)
	t.Logf("proxy rejects a failed Begin without closing the session: %v", proxy.RejectsBegin)
	t.Logf("%-8s %-11s %7s %6s %10s %6s %9s %9s", "outage", "begin-wait", "ok", "lost", "40001", "other", "slowest", "proxy max")
	n := 0
	for _, outageLen := range durations("WALPIN_OUTAGE_LENS", "1s,3s,8s") {
		for _, wait := range durations("WALPIN_OUTAGE_WAITS", "0s,5s,15s") {
			n++
			r := run(n, outageLen, wait)
			t.Logf("%-8v %-11v %7d %6d %10d %6d %9v %8.2fs", outageLen, wait, r.ok, r.lost, r.retryable, r.other, r.slowest.Round(10*time.Millisecond), r.waitMax)
			// A hung store answers or fails after -store-timeout (5s), so an outage
			// shorter than that is just a slow transaction: nothing fails, nothing
			// is retried. Only a longer one is seen.
			seen := mode != "hang" || outageLen > 6*time.Second
			if seen && wait > outageLen+2*time.Second && (r.waitMax < outageLen.Seconds()*0.5 || !strings.Contains(r.log, "the longest so far")) {
				t.Errorf("outage %v, wait %v: the proxy did not report the wait (max %.2fs)", outageLen, wait, r.waitMax)
			}
			if r.ok == 0 {
				t.Errorf("outage %v, wait %v: nothing succeeded, not even after the store came back", outageLen, wait)
			}
			if wait > outageLen+2*time.Second && (r.lost != 0 || r.retryable != 0 || r.other != 0) {
				t.Errorf("outage %v, wait %v: the wait covers the outage, yet %d sessions lost, %d retryable, %d other errors", outageLen, wait, r.lost, r.retryable, r.other)
			}
			if seen && wait == 0 && r.lost == 0 && r.retryable == 0 && r.other == 0 {
				t.Errorf("outage %v, wait 0: no client noticed the outage, so the test shows nothing", outageLen)
			}
			if proxy.RejectsBegin && r.lost != 0 {
				t.Errorf("outage %v, wait %v: %d sessions lost although the patched library keeps them", outageLen, wait, r.lost)
			}
		}
	}
}

// storeAddr is host:port of the store in a libpq connection string.
func storeAddr(dsn string) string {
	host, port := "localhost", "5432"
	for _, f := range strings.Fields(dsn) {
		if v, ok := strings.CutPrefix(f, "host="); ok {
			host = v
		}
		if v, ok := strings.CutPrefix(f, "port="); ok {
			port = v
		}
	}
	return net.JoinHostPort(host, port)
}

// hangProxy forwards TCP to the store and, when told to hang, stops passing
// bytes either way and parks new connections, without closing anything.
type hangProxy struct {
	ln     net.Listener
	target string
	hung   atomic.Bool
}

func newHangProxy(t *testing.T, target string) *hangProxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := &hangProxy{ln: ln, target: target}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go h.serve(c)
		}
	}()
	return h
}

func (h *hangProxy) port() int     { return h.ln.Addr().(*net.TCPAddr).Port }
func (h *hangProxy) set(hung bool) { h.hung.Store(hung) }
func (h *hangProxy) waitFree() bool {
	for h.hung.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

func (h *hangProxy) serve(c net.Conn) {
	defer c.Close()
	// A connection made during the hang is not answered until it is over, by
	// which time the client has given up on it.
	h.waitFree()
	s, err := net.Dial("tcp", h.target)
	if err != nil {
		return
	}
	defer s.Close()
	pipe := func(dst, src net.Conn) {
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if n > 0 {
				h.waitFree()
				if _, werr := dst.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				dst.Close()
				return
			}
		}
	}
	go pipe(s, c)
	pipe(c, s)
}

// durations reads a comma-separated list from the environment, so that the test
// can measure the outages and waits of the setup it is run on.
func durations(env, def string) []time.Duration {
	v := os.Getenv(env)
	if v == "" {
		v = def
	}
	var out []time.Duration
	for _, f := range strings.Split(v, ",") {
		d, err := time.ParseDuration(strings.TrimSpace(f))
		if err != nil {
			panic(env + ": " + err.Error())
		}
		out = append(out, d)
	}
	return out
}
