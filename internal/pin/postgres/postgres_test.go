package postgres

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/pin/pintest"
)

// newDB creates a database for one test on the server named by
// WALPIN_TEST_STORE_DSN (keyword=value form), and drops it afterwards.
func newDB(t testing.TB) string {
	t.Helper()
	base := os.Getenv("WALPIN_TEST_STORE_DSN")
	if base == "" {
		t.Skip("WALPIN_TEST_STORE_DSN is not set; dev/run.sh sets it")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	name := "pins_" + strings.ToLower(rand.Text())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer admin.Close(ctx)
		if _, err := admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})
	return base + " dbname=" + name
}

func newStore(t testing.TB) string {
	t.Helper()
	dsn := newDB(t)
	if err := Init(context.Background(), dsn); err != nil {
		t.Fatal(err)
	}
	return dsn
}

func mustOpen(t testing.TB, dsn string, minHold time.Duration, now func() time.Time) *Store {
	t.Helper()
	s, err := Open(context.Background(), dsn, minHold, now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestConformance(t *testing.T) {
	pintest.Run(t, func(t *testing.T, minHold time.Duration, now func() time.Time) (pin.Store, pin.Store) {
		dsn := newStore(t)
		return mustOpen(t, dsn, minHold, now), mustOpen(t, dsn, minHold, now)
	})
}

// A proxy whose pool is all taken can still renew its lease.
func TestHeartbeatDoesNotWaitForThePool(t *testing.T) {
	ctx := context.Background()
	s := mustOpen(t, newStore(t)+" pool_max_conns=1", 0, nil)
	busy, err := s.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Release()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := s.Heartbeat(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
}

func TestMissingStoreIsNotAnEmptyStore(t *testing.T) {
	ctx := context.Background()
	dsn := newDB(t)
	if _, err := Open(ctx, dsn, 0, nil); err == nil {
		t.Fatal("opened a database without a store")
	}
	if err := Init(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	if err := Init(ctx, dsn); err == nil {
		t.Fatal("Init overwrote an existing store")
	}
	if _, err := Open(ctx, dsn+" options='-c synchronous_commit=off'", 0, nil); err == nil {
		t.Fatal("opened with synchronous_commit off")
	}
	if _, err := Open(ctx, "port=nonsense password=hunter2", 0, nil); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("bad connection string: %v", err)
	}
}

// Releases, drains and transactions race on a few tenants. A pin must never be
// dropped while a transaction on it is in flight, and no call may fail.
func TestReleaseNeverDropsABusyPin(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dsn := newStore(t)
	proxy, runner := mustOpen(t, dsn, 0, nil), mustOpen(t, dsn, 0, nil)
	tenants := []string{"a", "b", "c"}
	stop := make(chan struct{})
	var workers, churn sync.WaitGroup
	for i := range 12 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			tenant := tenants[i%len(tenants)]
			for n := range 60 {
				owner, tok, err := proxy.Begin(ctx, tenant, []pin.Cluster{pin.Blue, pin.Green}[(i+n)%2])
				if err != nil {
					t.Error(err)
					return
				}
				snap, err := proxy.Snapshot(ctx)
				if err != nil {
					t.Error(err)
					return
				}
				found := false
				for _, p := range snap.Pins {
					found = found || p.Tenant == tenant && p.Owner == owner && p.InFlight > 0
				}
				if !found {
					t.Errorf("%s: pin on %s gone or moved while in flight", tenant, owner)
				}
				if err := proxy.Complete(ctx, tenant, tok, pin.LSN(n+1)); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	churn.Add(2)
	go func() {
		defer churn.Done()
		for {
			for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
				if _, err := runner.Release(ctx, c, 1<<40); err != nil {
					t.Error(err)
					return
				}
			}
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
	go func() {
		defer churn.Done()
		for n := 0; ; n++ {
			tenant := tenants[n%len(tenants)]
			id, _, pinned, err := runner.StartDrain(ctx, tenant, 20*time.Millisecond)
			if err != nil && err != pin.ErrDraining {
				t.Error(err)
				return
			}
			if pinned && err == nil {
				if _, err := runner.FinishDrain(ctx, tenant, id, 1<<40); err != nil {
					t.Error(err)
					return
				}
				if err := runner.CancelDrain(ctx, tenant, id); err != nil {
					t.Error(err)
					return
				}
			}
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	workers.Wait()
	close(stop)
	churn.Wait()
}

// relay forwards connections to the store server until it is frozen. Frozen, it
// keeps connections open and passes nothing on, like a network dropping packets.
func relay(t *testing.T, target string) (port string, freeze func()) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var frozen atomic.Bool
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		l.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
	})
	pipe := func(dst, src net.Conn) {
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if err != nil {
				return
			}
			if !frozen.Load() {
				dst.Write(buf[:n])
			}
		}
	}
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", target)
			if err != nil {
				in.Close()
				continue
			}
			mu.Lock()
			conns = append(conns, in, out)
			mu.Unlock()
			go pipe(out, in)
			go pipe(in, out)
		}
	}()
	_, port, _ = net.SplitHostPort(l.Addr().String())
	return port, func() { frozen.Store(true) }
}

// A store that stops answering must not hold a caller for ever.
func TestSilentStoreTimesOut(t *testing.T) {
	ctx := context.Background()
	dsn := newStore(t)
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	port, freeze := relay(t, net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))))
	s, err := Open(ctx, dsn+" host=127.0.0.1 sslmode=disable port="+port, 0, nil, WithTimeout(500*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	_, tok, err := s.Begin(ctx, "acme", pin.Blue)
	if err != nil {
		t.Fatal(err)
	}
	freeze()
	for name, call := range map[string]func() error{
		"Begin":     func() error { _, _, err := s.Begin(ctx, "acme", pin.Blue); return err },
		"Complete":  func() error { return s.Complete(ctx, "acme", tok, 1) },
		"Heartbeat": func() error { return s.Heartbeat(ctx, time.Second) },
		"Snapshot":  func() error { _, err := s.Snapshot(ctx); return err },
	} {
		start := time.Now()
		err := call()
		if d := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || d > 3*time.Second {
			t.Errorf("%s: %v after %s", name, err, d)
		}
	}
	start := time.Now()
	s.Close()
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("Close took %s", d)
	}
}

func BenchmarkBeginComplete(b *testing.B) {
	ctx := context.Background()
	s := mustOpen(b, newStore(b), 0, nil)
	for i := 0; b.Loop(); i++ {
		_, tx, err := s.Begin(ctx, "acme", pin.Blue)
		if err != nil {
			b.Fatal(err)
		}
		if err := s.Complete(ctx, "acme", tx, pin.LSN(i)); err != nil {
			b.Fatal(err)
		}
	}
}

// The pool has at least defaultPoolSize connections unless the connection
// string says otherwise, and single statements run at read committed even when
// the server's default is stricter.
func TestPoolSizeAndIsolation(t *testing.T) {
	dsn := newStore(t)
	s := mustOpen(t, dsn, 0, nil)
	if got := s.pool.Config().MaxConns; got < defaultPoolSize {
		t.Errorf("MaxConns = %d, want at least %d", got, defaultPoolSize)
	}
	var iso string
	if err := s.pool.QueryRow(context.Background(), "SHOW transaction_isolation").Scan(&iso); err != nil || iso != "read committed" {
		t.Errorf("isolation = %q, %v", iso, err)
	}
	if got := mustOpen(t, dsn+" pool_max_conns=3", 0, nil).pool.Config().MaxConns; got != 3 {
		t.Errorf("with pool_max_conns=3, MaxConns = %d", got)
	}
}

// An unknown token leaves the pin as it was: the record is deleted and the pin
// advanced in one statement, or neither.
func TestCompleteWithUnknownTokenChangesNothing(t *testing.T) {
	ctx := context.Background()
	s := mustOpen(t, newStore(t), 0, nil)
	_, tok, _, err := s.BeginEpoch(ctx, "acme", pin.Blue)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(ctx, "acme", tok+1000, 77); !errors.Is(err, pin.ErrUnknownToken) {
		t.Fatalf("Complete with a wrong token = %v", err)
	}
	var lsn int64
	if err := s.pool.QueryRow(ctx, "SELECT lsn FROM walpin_store.pins_now WHERE tenant = 'acme'").Scan(&lsn); err != nil || lsn != 0 {
		t.Fatalf("lsn = %d, %v; want 0", lsn, err)
	}
	if err := s.Complete(ctx, "acme", tok, 77); err != nil {
		t.Fatal(err)
	}
	if err := s.pool.QueryRow(ctx, "SELECT lsn FROM walpin_store.pins_now WHERE tenant = 'acme'").Scan(&lsn); err != nil || lsn != 77 {
		t.Fatalf("lsn = %d, %v; want 77", lsn, err)
	}
	if err := s.Complete(ctx, "acme", tok, 99); !errors.Is(err, pin.ErrUnknownToken) {
		t.Fatalf("second Complete = %v", err)
	}
}

// The conformance tests, with every Complete its own statement.
func TestConformanceWithoutBatching(t *testing.T) {
	pintest.Run(t, func(t *testing.T, minHold time.Duration, now func() time.Time) (pin.Store, pin.Store) {
		dsn := newStore(t)
		open := func() *Store {
			s, err := Open(context.Background(), dsn, minHold, now, WithCompleteFlushers(0))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.Close() })
			return s
		}
		return open(), open()
	})
}

// Many Completes at once end up as one record each and the highest position on
// each pin; a token used twice, or never issued, is unknown, and the pin does not
// move for it.
func TestBatchedCompletes(t *testing.T) {
	ctx := context.Background()
	s := mustOpen(t, newStore(t), 0, nil)
	if s.completes == nil {
		t.Fatal("batching is off by default")
	}
	tenants := []string{"a", "b", "c"}
	const perTenant = 200
	type txn struct {
		tenant string
		tok    pin.Token
		lsn    pin.LSN
	}
	var txns []txn
	for i := range perTenant {
		for _, tn := range tenants {
			_, tok, err := s.Begin(ctx, tn, pin.Blue)
			if err != nil {
				t.Fatal(err)
			}
			txns = append(txns, txn{tn, tok, pin.LSN(1000*(i+1) + len(tn))})
		}
	}
	errs := make(chan error, len(txns))
	for _, x := range txns {
		go func() { errs <- s.Complete(ctx, x.tenant, x.tok, x.lsn) }()
	}
	for range txns {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	for _, tn := range tenants {
		var lsn int64
		if err := s.pool.QueryRow(ctx, "SELECT lsn FROM walpin_store.pins_now WHERE tenant = $1", tn).Scan(&lsn); err != nil || lsn != 1000*perTenant+1 {
			t.Fatalf("%s: lsn = %d, %v; want %d", tn, lsn, err, 1000*perTenant+1)
		}
	}
	var left int
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM walpin_store.inflight").Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d records left, %v", left, err)
	}
	// Used twice and never issued, at the same moment as good ones.
	_, t1, _ := s.Begin(ctx, "a", pin.Blue)
	_, t2, _ := s.Begin(ctx, "b", pin.Blue)
	res := make(chan error, 6)
	for _, c := range []struct {
		tn  string
		tok pin.Token
		lsn pin.LSN
	}{{"a", t1, 5_000_000}, {"b", t2, 5_000_001}, {"c", t1 + 5000, 9_000_000}, {"a", t1, 8_000_000}} {
		go func() { res <- s.Complete(ctx, c.tn, c.tok, c.lsn) }()
	}
	unknown := 0
	for range 4 {
		if err := <-res; errors.Is(err, pin.ErrUnknownToken) {
			unknown++
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if unknown != 2 {
		t.Fatalf("%d unknown tokens, want 2", unknown)
	}
	var c int64
	if err := s.pool.QueryRow(ctx, "SELECT lsn FROM walpin_store.pins_now WHERE tenant = 'c'").Scan(&c); err != nil || c != 1000*perTenant+1 {
		t.Fatalf("pin c moved to %d, %v", c, err)
	}
}

// A closed store answers the Completes it still holds.
func TestCloseAnswersQueuedCompletes(t *testing.T) {
	ctx := context.Background()
	s := mustOpen(t, newStore(t), 0, nil)
	_, tok, err := s.Begin(ctx, "a", pin.Blue)
	if err != nil {
		t.Fatal(err)
	}
	s.completes.mu.Lock() // hold the queue so the call stays in it
	done := make(chan error, 1)
	go func() { done <- s.Complete(ctx, "a", tok, 1) }()
	time.Sleep(50 * time.Millisecond)
	s.completes.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s.Close()
	if err := s.Complete(ctx, "a", tok, 2); err == nil {
		t.Fatal("Complete on a closed store succeeded")
	}
}

// BenchmarkCompleteOneTenant: Begin and Complete from many goroutines on one
// tenant, the case that stalled. go test -bench CompleteOneTenant -cpu 64
func BenchmarkCompleteOneTenant(b *testing.B) {
	for _, n := range []int{0, 1, 2, 4} {
		b.Run(fmt.Sprintf("flushers=%d", n), func(b *testing.B) {
			ctx := context.Background()
			dsn := newStore(b)
			s, err := Open(ctx, dsn, 0, nil, WithCompleteFlushers(n))
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			var lsn atomic.Int64
			b.SetParallelism(8)
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					_, tok, err := s.Begin(ctx, "acme", pin.Blue)
					if err != nil {
						b.Error(err)
						return
					}
					if err := s.Complete(ctx, "acme", tok, pin.LSN(lsn.Add(1))); err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
}

// BenchmarkManyTenants: 64 goroutines over 16 tenants, Begin and Complete, by
// pool size and batching. go test -run XXX -bench ManyTenants -cpu 8
//
// WALPIN_BENCH_COMMIT_MS=3 makes every statement that writes txns take that much
// longer before it commits, standing in for a store that waits for a synchronous
// standby: the connection and the locks are held for the wait.
func BenchmarkManyTenants(b *testing.B) {
	par := 8 // times -cpu: 64 goroutines at -cpu 8; WALPIN_BENCH_PAR=1 is light load
	if v, err := strconv.Atoi(os.Getenv("WALPIN_BENCH_PAR")); err == nil && v > 0 {
		par = v
	}
	for _, pool := range []int{8, 32} {
		// Flushers for Complete and Begin, and calls that may go directly.
		for _, fl := range [][3]int{{0, 0, 0}, {2, 4, autoDirectCalls}, {DefaultCompleteFlushers, DefaultBeginFlushers, 0}, {DefaultCompleteFlushers, DefaultBeginFlushers, autoDirectCalls}} {
			b.Run(fmt.Sprintf("pool=%d/complete=%d,begin=%d,direct=%d", pool, fl[0], fl[1], fl[2]), func(b *testing.B) {
				ctx := context.Background()
				base := newStore(b)
				dsn := base + fmt.Sprintf(" pool_max_conns=%d", pool)
				if ms := os.Getenv("WALPIN_BENCH_COMMIT_MS"); ms != "" {
					c, err := pgx.Connect(ctx, base)
					if err != nil {
						b.Fatal(err)
					}
					if _, err := c.Exec(ctx, "CREATE FUNCTION walpin_store.slow() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep("+ms+"/1000.0); RETURN NULL; END $$;"+
						"DO $$ BEGIN FOR n IN 0..2 LOOP"+
						" EXECUTE format('CREATE TRIGGER slow_i AFTER INSERT ON walpin_store.txns_%s FOR EACH STATEMENT EXECUTE FUNCTION walpin_store.slow()', n);"+
						" EXECUTE format('CREATE TRIGGER slow_d AFTER DELETE ON walpin_store.txns_%s FOR EACH STATEMENT EXECUTE FUNCTION walpin_store.slow()', n);"+
						" END LOOP; END $$"); err != nil {
						b.Fatal(err)
					}
					c.Close(ctx)
				}
				s, err := Open(ctx, dsn, 0, nil, WithCompleteFlushers(fl[0]), WithBeginFlushers(fl[1]), WithDirectCalls(fl[2]))
				if err != nil {
					b.Fatal(err)
				}
				defer s.Close()
				var lsn, n atomic.Int64
				b.SetParallelism(par)
				b.ResetTimer()
				b.RunParallel(func(pb *testing.PB) {
					tn := fmt.Sprintf("t%d", n.Add(1)%16)
					for pb.Next() {
						_, tok, err := s.Begin(ctx, tn, pin.Blue)
						if err != nil {
							b.Error(err)
							return
						}
						if err := s.Complete(ctx, tn, tok, pin.LSN(lsn.Add(1))); err != nil {
							b.Error(err)
							return
						}
					}
				})
			})
		}
	}
}

// Many Begins at once: every call gets its own record, a pin made once with the
// first caller's preferred side, and nothing is left over.
func TestBatchedBegins(t *testing.T) {
	ctx := context.Background()
	s := mustOpen(t, newStore(t), 0, nil)
	if s.begins == nil {
		t.Fatal("begin batching is off by default")
	}
	const n = 400
	type got struct {
		tenant string
		owner  pin.Cluster
		tok    pin.Token
		err    error
	}
	out := make(chan got, n)
	for i := range n {
		go func() {
			tn := fmt.Sprintf("t%d", i%7)
			o, tok, err := s.Begin(ctx, tn, pin.Blue)
			out <- got{tn, o, tok, err}
		}()
	}
	seen := map[pin.Token]bool{}
	for range n {
		g := <-out
		if g.err != nil {
			t.Fatal(g.err)
		}
		if g.owner != pin.Blue || seen[g.tok] {
			t.Fatalf("owner %s, token %d seen before: %v", g.owner, g.tok, seen[g.tok])
		}
		seen[g.tok] = true
	}
	var recs, pins int
	if err := s.pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM walpin_store.inflight), (SELECT count(*) FROM walpin_store.pins)").Scan(&recs, &pins); err != nil || recs != n || pins != 7 {
		t.Fatalf("%d records, %d pins, %v; want %d and 7", recs, pins, err, n)
	}
	t.Logf("%d Begins in %d batches, %d of them with more than one call", s.begins.calls.Load(), s.begins.batches.Load(), s.begins.multi.Load())
	// A pin made by someone else keeps its owner whatever this call prefers.
	if _, err := s.pool.Exec(ctx, "INSERT INTO walpin_store.pins (tenant, owner) VALUES ('green1', 'green')"); err != nil {
		t.Fatal(err)
	}
	o, _, err := s.Begin(ctx, "green1", pin.Blue)
	if err != nil || o != pin.Green {
		t.Fatalf("owner %s, %v; want green", o, err)
	}
}

// A drain holds the Begins of its tenant only, also inside a batch.
func TestBatchedBeginsAndADrain(t *testing.T) {
	ctx := context.Background()
	s := mustOpen(t, newStore(t), 0, nil)
	for _, tn := range []string{"held", "free"} {
		_, tok, err := s.Begin(ctx, tn, pin.Blue)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.CompleteRead(ctx, tn, tok); err != nil {
			t.Fatal(err)
		}
	}
	id, _, ok, err := s.StartDrain(ctx, "held", time.Minute)
	if err != nil || !ok {
		t.Fatal(err, ok)
	}
	heldDone := make(chan error, 1)
	go func() { _, _, err := s.Begin(ctx, "held", pin.Blue); heldDone <- err }()
	free := make(chan error, 20)
	for range 20 {
		go func() { _, _, err := s.Begin(ctx, "free", pin.Blue); free <- err }()
	}
	for range 20 {
		if err := <-free; err != nil {
			t.Fatal(err)
		}
	}
	select {
	case err := <-heldDone:
		t.Fatalf("Begin on a draining tenant returned: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := s.CancelDrain(ctx, "held", id); err != nil {
		t.Fatal(err)
	}
	if err := <-heldDone; err != nil {
		t.Fatal(err)
	}
}

// A fenced holder's batched Begins are refused, and no record is made.
func TestBatchedBeginsFenced(t *testing.T) {
	ctx := context.Background()
	dsn := newStore(t)
	s := mustOpen(t, dsn, 0, nil)
	if err := s.Heartbeat(ctx, time.Nanosecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if _, err := s.Condemn(ctx); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 30)
	for i := range 30 {
		go func() { _, _, err := s.Begin(ctx, fmt.Sprintf("t%d", i%3), pin.Blue); errs <- err }()
	}
	for range 30 {
		if err := <-errs; !errors.Is(err, pin.ErrFenced) {
			t.Fatalf("Begin by a fenced holder = %v", err)
		}
	}
	var recs int
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM walpin_store.inflight").Scan(&recs); err != nil || recs != 0 {
		t.Fatalf("%d records, %v", recs, err)
	}
}

// A Begin whose caller gives up while it is queued leaves no record behind.
func TestCancelledQueuedBeginLeavesNoRecord(t *testing.T) {
	ctx := context.Background()
	s := mustOpen(t, newStore(t), 0, nil)
	// Make the pin, then hold every Begin in the queue.
	_, tok, err := s.Begin(ctx, "a", pin.Blue)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CompleteRead(ctx, "a", tok); err != nil {
		t.Fatal(err)
	}
	release, ok := s.begins.alone("a") // so the calls below queue
	if !ok {
		t.Fatal("the direct slot is taken")
	}
	defer release()
	for round := range 20 {
		cctx, cancel := context.WithCancel(ctx)
		type res struct {
			tok pin.Token
			err error
		}
		out := make(chan res, 10)
		for range 10 {
			go func() { _, tok, err := s.Begin(cctx, "a", pin.Blue); out <- res{tok, err} }()
		}
		// Cancel at different moments: before, while and after a flusher has them.
		time.Sleep(time.Duration(round*100) * time.Microsecond)
		cancel()
		for range 10 {
			if r := <-out; r.err == nil {
				// This caller got its token in time; it ends its transaction.
				if err := s.CompleteRead(ctx, "a", r.tok); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	// The records of the calls that gave up are deleted in the background.
	deadline := time.Now().Add(3 * time.Second)
	for {
		var left int
		if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM walpin_store.inflight").Scan(&left); err != nil {
			t.Fatal(err)
		}
		if left == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d records left by cancelled Begins", left)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Batches of Begins and Completes, Release and drains all at once on a few
// tenants: no call fails, nothing is left in flight, and the test says how often
// the server had to break a deadlock.
func TestBatchesReleaseAndDrainsTogether(t *testing.T) {
	ctx := context.Background()
	dsn := newStore(t)
	s := mustOpen(t, dsn, 0, nil)
	runner := mustOpen(t, dsn, 0, nil)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var lsn, done atomic.Int64
	fail := make(chan error, 100)
	report := func(err error) {
		select {
		case fail <- err:
		default:
		}
	}
	for w := range 48 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				tn := fmt.Sprintf("t%d", (w+i)%5)
				_, tok, err := s.Begin(ctx, tn, pin.Blue)
				if err != nil {
					report(fmt.Errorf("Begin: %w", err))
					return
				}
				if i%4 == 0 {
					err = s.CompleteRead(ctx, tn, tok)
				} else {
					err = s.Complete(ctx, tn, tok, pin.LSN(lsn.Add(1)))
				}
				if err != nil {
					report(fmt.Errorf("Complete: %w", err))
					return
				}
				done.Add(1)
			}
		}()
	}
	var released, drained atomic.Int64
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			n, err := runner.Release(ctx, pin.Blue, math.MaxInt64)
			if err != nil {
				report(fmt.Errorf("Release: %w", err))
				return
			}
			released.Add(int64(n))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			tn := fmt.Sprintf("t%d", i%5)
			id, _, pinned, err := runner.StartDrain(ctx, tn, 50*time.Millisecond)
			if err != nil && !errors.Is(err, pin.ErrDraining) {
				report(fmt.Errorf("StartDrain: %w", err))
				return
			}
			if err != nil || !pinned {
				continue
			}
			ok, err := runner.FinishDrain(ctx, tn, id, math.MaxInt64)
			if err != nil {
				report(fmt.Errorf("FinishDrain: %w", err))
				return
			}
			if ok {
				drained.Add(1)
				continue
			}
			if err := runner.CancelDrain(ctx, tn, id); err != nil {
				report(fmt.Errorf("CancelDrain: %w", err))
				return
			}
		}
	}()
	time.Sleep(4 * time.Second)
	close(stop)
	wg.Wait()
	select {
	case err := <-fail:
		t.Fatal(err)
	default:
	}
	var left int
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM walpin_store.inflight").Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d records left, %v", left, err)
	}
	t.Logf("%d transactions, %d pins released, %d drained; deadlocks broken and retried: proxy %d, runner %d; Begin batches %d (%d with several calls), Complete batches %d (%d)",
		done.Load(), released.Load(), drained.Load(), s.victims.Load(), runner.victims.Load(),
		s.begins.batches.Load(), s.begins.multi.Load(), s.completes.batches.Load(), s.completes.multi.Load())
}

// Reads and writes that end in the same batches: a read removes its record and
// leaves its tenant's pin exactly as it was; a write beside it advances its own.
func TestBatchedReadsAndWrites(t *testing.T) {
	ctx := context.Background()
	s := mustOpen(t, newStore(t), 0, nil)
	const n = 300
	type txn struct {
		tenant string
		tok    pin.Token
	}
	var reads, writes, mixed []txn
	for range n {
		for _, x := range []struct {
			tenant string
			list   *[]txn
		}{{"readonly", &reads}, {"written", &writes}, {"both", &mixed}} {
			_, tok, err := s.Begin(ctx, x.tenant, pin.Blue)
			if err != nil {
				t.Fatal(err)
			}
			*x.list = append(*x.list, txn{x.tenant, tok})
		}
	}
	// One write first, so that "readonly" and "both" have a pin to keep.
	type state struct{ lsn, lastWrite int64 }
	pinOf := func(tenant string) (p state) {
		if err := s.pool.QueryRow(ctx, "SELECT lsn, last_write FROM walpin_store.pins_now WHERE tenant = $1", tenant).Scan(&p.lsn, &p.lastWrite); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if err := s.Complete(ctx, "both", mixed[0].tok, 777); err != nil {
		t.Fatal(err)
	}
	before, beforeBoth := pinOf("readonly"), pinOf("both")
	errs := make(chan error, 3*n)
	for i := range n {
		go func() { errs <- s.CompleteRead(ctx, "readonly", reads[i].tok) }()
		go func() { errs <- s.Complete(ctx, "written", writes[i].tok, pin.LSN(1000+i)) }()
		if i > 0 {
			go func() { errs <- s.CompleteRead(ctx, "both", mixed[i].tok) }()
		}
	}
	for range 3*n - 1 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if s.completes.multi.Load() == 0 {
		t.Fatal("no batch of several calls: the test did not exercise batching")
	}
	if got := pinOf("readonly"); got != before {
		t.Fatalf("reads moved the pin: %+v, was %+v", got, before)
	}
	if got := pinOf("both"); got != beforeBoth {
		t.Fatalf("reads moved a written tenant's pin: %+v, was %+v", got, beforeBoth)
	}
	if got := pinOf("written"); got.lsn != 1000+n-1 {
		t.Fatalf("written: lsn %d, want %d", got.lsn, 1000+n-1)
	}
	var left int
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM walpin_store.inflight").Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d records left, %v", left, err)
	}
	// A read token used twice, and one never issued.
	if err := s.CompleteRead(ctx, "readonly", reads[0].tok); !errors.Is(err, pin.ErrUnknownToken) {
		t.Fatalf("second use: %v", err)
	}
}
