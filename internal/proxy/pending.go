package proxy

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// loginGate bounds the connections that are still logging in. The library can
// do that itself, but it closes the extra ones without a word and tells nobody;
// through this hook the client gets an error message, and the proxy logs and
// counts the refusal.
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

var errTooManyLogins = errors.New("proxy: too many connections logging in at once")

func (g *loginGate) Run(_ context.Context, serve func()) error {
	n := g.inside.Add(1)
	defer g.inside.Add(-1)
	if int(n)-g.sessions() > g.limit {
		g.refuse()
		return errTooManyLogins
	}
	serve()
	return nil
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
		g.logf("login refused: more than %d connections were logging in at once (-max-pending-logins). The client is told to retry. Raise the limit if this many clients may connect together; walpin_proxy_pending_refused_logins_total counts these (logged at most every 10 s)", g.limit)
	} else {
		g.logf("%d more logins refused since the last report: more than %d logging in at once (-max-pending-logins); %d in all", total-g.told, g.limit, total)
	}
	g.told, g.logged = total, now
}
