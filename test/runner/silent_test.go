//go:build runner

package runner_test

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pg"
	"github.com/apjapj/walpin/internal/pin"
)

// silentRelay passes connections on to target until frozen. Frozen, it keeps
// them open and passes nothing: a server or network that has gone silent.
func silentRelay(t *testing.T, target string) (port string, freeze func()) {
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

// A cluster that stops answering must not hold the runner for ever: its pass
// has no deadline of its own, and while one call waits nothing is released or
// drained on either side.
func TestSilentClusterTimesOut(t *testing.T) {
	setup(t) // the clusters must be up
	port, freeze := silentRelay(t, "blue:5432")
	const timeout, lock = 500 * time.Millisecond, 300 * time.Millisecond
	ctx := context.Background()
	c, err := pg.Open(ctx, pg.Config{
		BlueDSN:  "host=127.0.0.1 sslmode=disable user=postgres dbname=postgres port=" + port,
		GreenDSN: greenDSN, LockTimeout: lock, Timeout: timeout,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	if _, err := c.CurrentLSN(ctx, pin.Blue); err != nil {
		t.Fatal(err)
	}
	freeze()
	calls := []struct {
		name string
		f    func() error
	}{
		{"Confirmed", func() error { _, err := c.Confirmed(ctx, pin.Blue); return err }},
		{"Slot", func() error { _, err := c.Slot(ctx, pin.Blue); return err }},
		{"CurrentLSN", func() error { _, err := c.CurrentLSN(ctx, pin.Blue); return err }},
		{"StoreRecord", func() error { _, err := c.StoreRecord(ctx, pin.Blue, 1); return err }},
		{"Fence", func() error { _, err := c.Fence(ctx, pin.Blue, "gone"); return err }},
		{"Prune", func() error { _, err := c.Prune(ctx); return err }},
		{"Register", func() error { return c.Register(ctx, "silent-test") }},
		{"RecordStore", func() error { return c.RecordStore(ctx, pin.Epoch{System: "silent-test", Timeline: 1}) }},
	}
	type result struct {
		name string
		took time.Duration
		err  error
	}
	results := make(chan result, len(calls))
	pending := map[string]bool{}
	for _, call := range calls {
		pending[call.name] = true
		go func() {
			start := time.Now()
			err := call.f()
			results <- result{call.name, time.Since(start), err}
		}()
	}
	// The longest call waits three times for locks and has the call timeout
	// besides; the rest is margin for a loaded host. The pool has 4 connections,
	// so some calls also wait for one.
	const limit = 2*(timeout+3*lock) + 3*time.Second
	late := time.After(limit)
wait:
	for range calls {
		select {
		case r := <-results:
			delete(pending, r.name)
			if r.err == nil {
				t.Errorf("%s succeeded against a silent cluster", r.name)
			}
			t.Logf("%-12s %7v  %v", r.name, r.took.Round(time.Millisecond), r.err)
		case <-late:
			break wait
		}
	}
	for name := range pending {
		t.Errorf("%s had not returned %v after blue went silent", name, limit)
	}

	// Open against a cluster that is silent from the start gives up too.
	start := time.Now()
	c2, err := pg.Open(ctx, pg.Config{
		BlueDSN:  "host=127.0.0.1 sslmode=disable user=postgres dbname=postgres port=" + port,
		GreenDSN: greenDSN, Timeout: timeout,
	})
	if err == nil {
		c2.Close()
		t.Error("Open succeeded against a silent cluster")
	}
	if took := time.Since(start); took > timeout+3*time.Second {
		t.Errorf("Open against a silent cluster took %v", took.Round(time.Millisecond))
	}

	// Closing must not wait for the silent cluster either: the runner is on its
	// way out. The driver alone would wait up to 15 seconds here.
	start = time.Now()
	c.Close()
	t.Logf("Close        %7v", time.Since(start).Round(time.Millisecond))
	if took := time.Since(start); took > timeout+time.Second {
		t.Errorf("Close after a silent cluster took %v", took.Round(time.Millisecond))
	}
}
