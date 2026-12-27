package postgres

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"
)

// A connection that does not finish opening fails at the connect limit, not at
// the caller's own, later deadline: the caller waits for that one connection
// and needs the time left to try again.
func TestConnectLimit(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() { // accepts, never answers
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	for _, c := range []struct {
		extra string
		want  time.Duration
	}{{"", DefaultConnectTimeout}, {" connect_timeout=1", time.Second}} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		pool, err := connect(ctx, fmt.Sprintf("host=127.0.0.1 port=%d user=u dbname=d sslmode=disable%s", port, c.extra), 4)
		if err != nil {
			t.Fatal(err)
		}
		if got := pool.Config().ConnConfig.ConnectTimeout; got != c.want {
			t.Errorf("connect limit with %q = %v, want %v", c.extra, got, c.want)
		}
		start := time.Now()
		conn, err := pool.Acquire(ctx)
		if err == nil {
			conn.Release()
			t.Fatal("a server that never answers gave a connection")
		}
		if took := time.Since(start); took < c.want-200*time.Millisecond || took > c.want+2*time.Second {
			t.Errorf("with %q the connection failed after %v, want about %v: %v", c.extra, took.Round(time.Millisecond), c.want, err)
		}
		pool.Close()
		cancel()
	}
}

// With WithMinConns the connections are open when Open returns.
func TestMinConnsOpenAtStart(t *testing.T) {
	dsn := newStore(t) + " pool_max_conns=6"
	open := func(o ...Option) int32 {
		s, err := Open(context.Background(), dsn, 0, nil, o...)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		return s.pool.Stat().TotalConns()
	}
	if got := open(); got > 2 {
		t.Errorf("without the option %d connections were open after Open, want the one or two it used", got)
	}
	if got := open(WithMinConns(-1)); got != 6 {
		t.Errorf("WithMinConns(-1): %d connections open after Open, want all 6", got)
	}
	if got := open(WithMinConns(4)); got < 4 {
		t.Errorf("WithMinConns(4): %d connections open after Open, want at least 4", got)
	}
	if got := open(WithMinConns(50)); got != 6 {
		t.Errorf("WithMinConns(50): %d connections open after Open, want the pool's 6", got)
	}
}
