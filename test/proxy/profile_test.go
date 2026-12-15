//go:build proxy

package proxy_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/pin/postgres"
	"github.com/apjapj/walpin/internal/pin/sqlite"
	"github.com/apjapj/walpin/internal/proxy"
)

// TestProfileBusyTenant drives one tenant with PROFILE_CLIENTS clients for
// PROFILE_SECS seconds and writes CPU, mutex and block profiles to PROFILE_DIR.
// PROFILE_MODE: direct (straight to blue), sqlite (store on disk) or shm (store
// in PROFILE_SHM). Not part of the normal run: it skips without PROFILE_DIR.
func TestProfileBusyTenant(t *testing.T) {
	dir := os.Getenv("PROFILE_DIR")
	if dir == "" {
		t.Skip("PROFILE_DIR not set")
	}
	mode := os.Getenv("PROFILE_MODE")
	clients, secs := 4, 15
	fmt.Sscan(os.Getenv("PROFILE_CLIENTS"), &clients)
	fmt.Sscan(os.Getenv("PROFILE_SECS"), &secs)
	e := setup(t)
	addr := e.addr
	switch mode {
	case "direct":
		addr = "blue:5432"
	case "shm":
		path := filepath.Join(os.Getenv("PROFILE_SHM"), fmt.Sprintf("pins-%d.db", time.Now().UnixNano()))
		if err := sqlite.Init(e.ctx, path); err != nil {
			t.Fatal(err)
		}
		st, err := sqlite.Open(e.ctx, path, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close(); os.Remove(path) })
		addr = e.startProxy(t, func(o *proxy.Options) { o.Store = st })
	case "pg":
		base := os.Getenv("WALPIN_TEST_STORE_DSN")
		if base == "" {
			t.Skip("WALPIN_TEST_STORE_DSN not set")
		}
		db := fmt.Sprintf("prof_%d", time.Now().UnixNano())
		admin := func(sql string) {
			if out, err := exec.Command("psql", base, "-XqtA", "-v", "ON_ERROR_STOP=1", "-c", sql).CombinedOutput(); err != nil {
				t.Fatalf("%s: %v\n%s", sql, err, out)
			}
		}
		admin("CREATE DATABASE " + db)
		t.Cleanup(func() { admin("DROP DATABASE " + db + " WITH (FORCE)") })
		dsn := strings.TrimSpace(base) + " dbname=" + db
		if err := postgres.Init(e.ctx, dsn); err != nil {
			t.Fatal(err)
		}
		st, err := postgres.Open(e.ctx, dsn, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		addr = e.startProxy(t, func(o *proxy.Options) { o.Store = st })
	}
	var n, failed atomic.Int64
	var mu sync.Mutex
	var lat []time.Duration
	start := time.Now().UnixNano()
	end := time.Now().Add(time.Duration(secs) * time.Second)
	runtime.SetMutexProfileFraction(5)
	runtime.SetBlockProfileRate(1000) // ns
	cpu, _ := os.Create(filepath.Join(dir, mode+".cpu"))
	pprof.StartCPUProfile(cpu)
	var wg sync.WaitGroup
	for c := 0; c < clients; c++ {
		wg.Add(1)
		go func(c int) {
			defer wg.Done()
			user := "postgres"
			dsn := fmt.Sprintf("postgres://%s@%s/acme?sslmode=disable", user, addr)
			if mode == "direct" {
				dsn = fmt.Sprintf("postgres://%s@%s/postgres?sslmode=disable", user, addr)
			}
			conn, err := pgx.Connect(e.ctx, dsn)
			if err != nil {
				t.Errorf("connect: %v", err)
				return
			}
			defer conn.Close(e.ctx)
			var mine []time.Duration
			for i := 0; time.Now().Before(end); i++ {
				t0 := time.Now()
				tx, err := conn.Begin(e.ctx)
				if err == nil {
					_, err = tx.Exec(e.ctx, "INSERT INTO customers VALUES ($1, 'x')", fmt.Sprintf("p-%s-%d-%d-%d", mode, start, c, i))
					if err == nil {
						err = tx.Commit(e.ctx)
					} else {
						tx.Rollback(e.ctx)
					}
				}
				if err != nil {
					failed.Add(1)
					continue
				}
				n.Add(1)
				mine = append(mine, time.Since(t0))
			}
			mu.Lock()
			lat = append(lat, mine...)
			mu.Unlock()
		}(c)
	}
	wg.Wait()
	pprof.StopCPUProfile()
	cpu.Close()
	for _, p := range []string{"mutex", "block"} {
		f, _ := os.Create(filepath.Join(dir, mode+"."+p))
		pprof.Lookup(p).WriteTo(f, 0)
		f.Close()
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	var sum time.Duration
	for _, d := range lat {
		sum += d
	}
	if len(lat) == 0 {
		t.Fatalf("no transactions; %d failed", failed.Load())
	}
	t.Logf("RESULT mode=%s clients=%d tps=%.0f mean=%v p50=%v p95=%v p99=%v failed=%d",
		mode, clients, float64(n.Load())/float64(secs), (sum / time.Duration(len(lat))).Round(10*time.Microsecond),
		lat[len(lat)/2].Round(10*time.Microsecond), lat[len(lat)*95/100].Round(10*time.Microsecond),
		lat[len(lat)*99/100].Round(10*time.Microsecond), failed.Load())
}
