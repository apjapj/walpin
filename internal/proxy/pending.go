package proxy

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// loginGate counts the connections that are still logging in, so that a login
// that finds too many can be refused with a message, logged and counted. The
// library has a limit of its own, but it closes the extra connections without
// a word and tells nobody; that one is kept far above this one, against floods.
//
// The library runs every connection inside Run, from accept to close. A
// connection is logging in while it is inside Run and not yet a session.
type loginGate struct {
	limit    int
	sessions func() int
	logf     func(string, ...any)

	inside  atomic.Int64
	refused atomic.Int64

	mu     sync.Mutex
	logged time.Time
	told   int64 // refusals already reported in the log
}

// Run only counts: the refusal is made at login, where the client can be told why.
func (g *loginGate) Run(_ context.Context, serve func()) error {
	g.inside.Add(1)
	defer g.inside.Add(-1)
	serve()
	return nil
}

// over reports whether more connections are logging in than the limit, the caller's included.
func (g *loginGate) over() bool {
	return g != nil && int(g.inside.Load())-g.sessions() > g.limit
}

// refuse counts one refusal and logs the first, then at most one line every ten seconds.
func (g *loginGate) refuse() {
	total := g.refused.Add(1)
	if g.logf == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if g.told != 0 && now.Sub(g.logged) < 10*time.Second {
		return
	}
	if g.told == 0 {
		g.logf("login refused: more than %d connections were logging in at once (-max-pending-logins). The client is told to try again. Raise the limit if this many clients may connect together; walpin_proxy_pending_refused_logins_total counts these (logged at most every 10 s)", g.limit)
	} else {
		g.logf("%d more logins refused since the last report: more than %d logging in at once (-max-pending-logins); %d in all", total-g.told, g.limit, total)
	}
	g.told, g.logged = total, now
}
