package postgres

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/apjapj/walpin/internal/pin"
)

// stallRelay passes connections on to a server and can stop passing bytes in both
// directions without closing anything: a server or a network that has gone
// silent. New connections are accepted and then get no answer either.
type stallRelay struct {
	ln     net.Listener
	target string
	mu     sync.Mutex
	open   chan struct{} // closed while bytes pass
	conns  []net.Conn
}

func newRelay(t testing.TB, target string) *stallRelay {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &stallRelay{ln: ln, target: target, open: make(chan struct{})}
	close(r.open)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go r.serve(c)
		}
	}()
	t.Cleanup(func() {
		r.thaw()
		ln.Close()
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, c := range r.conns {
			c.Close()
		}
	})
	return r
}

func (r *stallRelay) port() int { return r.ln.Addr().(*net.TCPAddr).Port }

func (r *stallRelay) gate() chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.open
}

func (r *stallRelay) freeze() {
	r.mu.Lock()
	defer r.mu.Unlock()
	select {
	case <-r.open:
		r.open = make(chan struct{})
	default:
	}
}

func (r *stallRelay) thaw() {
	r.mu.Lock()
	defer r.mu.Unlock()
	select {
	case <-r.open:
	default:
		close(r.open)
	}
}

func (r *stallRelay) serve(c net.Conn) {
	<-r.gate()
	up, err := net.Dial("tcp", r.target)
	if err != nil {
		c.Close()
		return
	}
	r.mu.Lock()
	r.conns = append(r.conns, c, up)
	r.mu.Unlock()
	pass := func(dst, src net.Conn) {
		defer dst.Close()
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if n > 0 {
				<-r.gate()
				if _, werr := dst.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	go pass(up, c)
	go pass(c, up)
}

// Every call to a store whose server has gone silent returns within the call
// timeout, whatever context the caller gave, and the store works again when
// the server answers again.
func TestSilentServerEveryCall(t *testing.T) {
	dsn := newStore(t)
	cfg, err := pgconn.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	r := newRelay(t, net.JoinHostPort(cfg.Host, fmt.Sprint(cfg.Port)))
	const timeout = time.Second
	s, err := Open(context.Background(), fmt.Sprintf("%s host=127.0.0.1 port=%d", dsn, r.port()), 0, nil, WithTimeout(timeout))
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			r.thaw()
			s.Close()
		}
	})
	ctx := context.Background()
	if err := s.Heartbeat(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
	begin := func() pin.Token {
		t.Helper()
		_, tok, err := s.Begin(ctx, "acme", pin.Blue)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	write, read := begin(), begin()

	calls := []struct {
		name string
		f    func() error
	}{
		{"Epoch", func() error { _, err := s.Epoch(ctx); return err }},
		{"Begin", func() error { _, _, err := s.Begin(ctx, "acme", pin.Blue); return err }},
		{"Begin, another tenant", func() error { _, _, err := s.Begin(ctx, "other", pin.Blue); return err }},
		{"BeginEpoch", func() error { _, _, _, err := s.BeginEpoch(ctx, "acme", pin.Blue); return err }},
		{"Complete", func() error { return s.Complete(ctx, "acme", write, 1) }},
		{"CompleteRead", func() error { return s.CompleteRead(ctx, "acme", read) }},
		{"Release", func() error {
			s.rotated.Store(0) // the look for a table to empty is due
			_, err := s.Release(ctx, pin.Blue, 1)
			return err
		}},
		{"StartDrain", func() error { _, _, _, err := s.StartDrain(ctx, "acme", time.Minute); return err }},
		{"FinishDrain", func() error { _, err := s.FinishDrain(ctx, "acme", 1, 1); return err }},
		{"InFlight", func() error { _, err := s.InFlight(ctx, "acme"); return err }},
		{"CancelDrain", func() error { return s.CancelDrain(ctx, "acme", 1) }},
		{"Heartbeat", func() error { return s.Heartbeat(ctx, time.Minute) }},
		{"Condemn", func() error { _, err := s.Condemn(ctx); return err }},
		{"Reap", func() error { _, err := s.Reap(ctx, "gone", nil); return err }},
		{"Snapshot", func() error { _, err := s.Snapshot(ctx); return err }},
		{"RampGet", func() error { _, _, err := s.RampGet(ctx); return err }},
		{"RampSet", func() error { _, err := s.RampSet(ctx, "{}", "test", "", true); return err }},
		{"RampPause", func() error { _, err := s.RampPause(ctx, true, "test", "test"); return err }},
		{"RampHistory", func() error { _, err := s.RampHistory(ctx, 5); return err }},
		{"Health", func() error { _, err := s.Health(ctx); return err }},
	}

	r.freeze()
	// A call may also wait once for a connection that the one before it
	// spoiled, within its own timeout; the margin is for a loaded test host.
	const limit = timeout + 2*time.Second
	type result struct {
		name string
		took time.Duration
		err  error
	}
	results := make(chan result, len(calls))
	for _, c := range calls {
		go func() {
			start := time.Now()
			err := c.f()
			results <- result{c.name, time.Since(start), err}
		}()
	}
	pending := map[string]bool{}
	for _, c := range calls {
		pending[c.name] = true
	}
	late := time.After(limit)
wait:
	for range calls {
		select {
		case res := <-results:
			delete(pending, res.name)
			if res.err == nil {
				t.Errorf("%s succeeded against a silent server", res.name)
			}
			t.Logf("%-22s %7v  %v", res.name, res.took.Round(time.Millisecond), res.err)
		case <-late:
			break wait
		}
	}
	for name := range pending {
		t.Errorf("%s had not returned %v after the server went silent (call timeout %v)", name, limit, timeout)
	}

	r.thaw()
	// The calls that hung, if any, are let go before the store is used again.
	if len(pending) > 0 {
		return
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, tok, err := s.Begin(ctx, "after", pin.Blue)
		if err == nil {
			if err := s.Complete(ctx, "after", tok, 2); err != nil {
				t.Errorf("Complete after the server answered again: %v", err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the store did not work again within 10 s of the server answering: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Close against a silent server waits no longer than the call timeout.
	r.freeze()
	start := time.Now()
	s.Close()
	closed = true
	if took := time.Since(start); took > limit {
		t.Errorf("Close against a silent server took %v, want at most about %v", took.Round(time.Millisecond), timeout)
	}
}
