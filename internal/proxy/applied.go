package proxy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/DataDog/pg-proxy/pkg/listener"
	"github.com/DataDog/pg-proxy/pkg/session"
)

// Settings the proxy can apply for a client. The library does not forward the
// settings a client sends at login, and walpin resets the connection when a
// transaction ends, so walpin keeps them itself: for each client session it
// remembers what was asked at login and what the client changed later, and sets
// them on the connection when a transaction starts, in the message that
// already enters the guard. The reset at the end of the transaction undoes
// them, so the next client, who may be another tenant's, does not inherit them.

var (
	// A duration as PostgreSQL reads one: a number and an optional unit.
	durationValue = regexp.MustCompile(`^\s*[0-9]+(\.[0-9]+)?\s*(us|ms|s|min|h|d)?\s*$`)
	boolValue     = regexp.MustCompile(`^\s*(?i:on|off|true|false|yes|no|0|1)\s*$`)
)

// applicable maps each setting the proxy applies to a check of its value.
var applicable = map[string]func(string) bool{
	"search_path":                         func(v string) bool { return len(v) <= 1024 && v != "" },
	"application_name":                    func(v string) bool { return len(v) <= 1024 },
	"statement_timeout":                   durationValue.MatchString,
	"lock_timeout":                        durationValue.MatchString,
	"idle_in_transaction_session_timeout": durationValue.MatchString,
	"default_transaction_isolation": func(v string) bool {
		return slices.Contains([]string{"read uncommitted", "read committed", "repeatable read", "serializable"},
			strings.ToLower(strings.Join(strings.Fields(v), " ")))
	},
	"default_transaction_read_only":  boolValue.MatchString,
	"default_transaction_deferrable": boolValue.MatchString,
}

// applicableNames are the keys of applicable, sorted.
var applicableNames = func() []string {
	n := make([]string, 0, len(applicable))
	for k := range applicable {
		n = append(n, k)
	}
	slices.Sort(n)
	return n
}()

// resetApplied puts the settings above back before the guard is left, so that
// they cannot hold up the proxy's own statements, nor make them read-only.
var resetApplied = "RESET " + strings.Join(applicableNames, "; RESET ")

// settingValue accepts a value of a setting the proxy applies. Dollar quoting
// carries it into SQL, so it must not contain the tag, nor a NUL.
func settingValue(name, v string) bool {
	check, ok := applicable[name]
	return ok && check(v) && !strings.Contains(v, "$walpin$") && !strings.ContainsRune(v, 0)
}

// splitOptions splits a connection's options string as PostgreSQL does: at
// white space, which a backslash keeps in the word.
func splitOptions(s string) []string {
	var words []string
	var w strings.Builder
	in := false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\' && i+1 < len(s):
			i++
			w.WriteByte(s[i])
			in = true
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f':
			if in {
				words = append(words, w.String())
				w.Reset()
				in = false
			}
		default:
			w.WriteByte(c)
			in = true
		}
	}
	if in {
		words = append(words, w.String())
	}
	return words
}

// parseOptions reads a client's options string. It returns the settings the
// proxy applies and whether anything else was in it, other than options for PG
// Proxy itself.
func parseOptions(raw string) (apply map[string]string, ok bool) {
	v, err := url.PathUnescape(raw)
	if err != nil {
		return nil, false
	}
	apply = map[string]string{}
	words := splitOptions(pgProxyOption.ReplaceAllString(v, " "))
	for i := 0; i < len(words); i++ {
		var assign string
		switch w := words[i]; {
		case w == "-c" && i+1 < len(words):
			i++
			assign = words[i]
		case strings.HasPrefix(w, "-c"):
			assign = w[2:]
		case strings.HasPrefix(w, "--"):
			assign = w[2:]
		default:
			return nil, false
		}
		name, value, found := strings.Cut(assign, "=")
		name = strings.ToLower(strings.ReplaceAll(name, "-", "_"))
		if !found || !settingValue(name, value) {
			return nil, false
		}
		apply[name] = value
	}
	return apply, true
}

// state is what is applied to one client session's transactions.
type state struct {
	mu    sync.Mutex
	apply map[string]string
	sql   string // the statement that applies them, or empty
	// returning is closed when the server connection of the session's last
	// transaction is back in the pool; nil if none is on its way.
	returning chan struct{}
}

// willReturn notes that the connection of the session's last transaction is
// being returned in the background; ch is closed when it is back.
func (s *state) willReturn(ch chan struct{}) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.returning = ch
	s.mu.Unlock()
}

// awaitReturn waits, for at most d, until the connection of the session's last
// transaction is back in the pool, and says whether the wait ran out. The
// client is answered before that connection is returned, so a client that
// sends its next statement at once would otherwise be given a second
// connection while the first is on its way back.
func (s *state) awaitReturn(ctx context.Context, d time.Duration) (timedOut bool) {
	if s == nil {
		return false
	}
	s.mu.Lock()
	ch := s.returning
	s.mu.Unlock()
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return false
	default:
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ch:
		return false
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (s *state) set(apply map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.apply == nil {
		s.apply = map[string]string{}
	}
	for k, v := range apply {
		s.apply[k] = v
	}
	s.sql = ""
	if len(s.apply) == 0 {
		return
	}
	names := make([]string, 0, len(s.apply))
	for k := range s.apply {
		names = append(names, k)
	}
	slices.Sort(names)
	calls := make([]string, len(names))
	for i, n := range names {
		calls[i] = "pg_catalog.set_config('" + n + "', $walpin$" + s.apply[n] + "$walpin$, false)"
	}
	s.sql = "SELECT " + strings.Join(calls, ", ")
}

// statement returns the SQL that applies the session's settings, or "".
func (s *state) statement() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sql
}

// learn records settings the client changed since the transaction started, so
// that the next transaction has them. It returns the names it could not keep.
func (s *state) learn(before, after string) (kept map[string]string, other []string) {
	b, a := strings.Split(before, "\x1f"), strings.Split(after, "\x1f")
	if len(b) != len(watched) || len(a) != len(watched) {
		return nil, nil
	}
	kept = map[string]string{}
	for i, n := range watched {
		if b[i] == a[i] {
			continue
		}
		if _, ok := applicable[n]; ok && settingValue(n, a[i]) {
			kept[n] = a[i]
		} else {
			other = append(other, n)
		}
	}
	return kept, other
}

// Sessions are told apart by a name added to the service the library sees, so
// that a transaction's checkout, which carries only the library's metric tags,
// finds its client's state.
const serviceMark = "|ws:"

func splitService(service string) (user, id string) {
	if i := strings.LastIndex(service, serviceMark); i >= 0 {
		return service[:i], service[i+len(serviceMark):]
	}
	return service, ""
}

// stateOf finds the state of the session a checkout is for.
func (i *Inventory) stateOf(req session.LinkRequest) *state {
	for _, tag := range req.MetricTags {
		if svc, ok := strings.CutPrefix(tag, "client_service_account:"); ok {
			if _, id := splitService(svc); id != "" {
				if v, ok := i.states.Load(id); ok {
					return v.(*state)
				}
			}
		}
	}
	return nil
}

// newState starts the state of a client that has logged in, and returns the
// service to give the library.
func (i *Inventory) newState(user string, apply map[string]string) string {
	var raw [8]byte
	rand.Read(raw[:])
	id := hex.EncodeToString(raw[:])
	st := &state{}
	st.set(apply)
	i.states.Store(id, st)
	// A login that goes no further is never deregistered; forget it after a while.
	now := time.Now()
	i.pendingMu.Lock()
	for old, at := range i.pending {
		if now.Sub(at) > time.Minute {
			delete(i.pending, old)
			i.states.Delete(old)
		}
	}
	i.pending[id] = now
	i.pendingMu.Unlock()
	return user + serviceMark + id
}

// admission lets the library count sessions by user, as it did before each
// session had a name of its own, and forgets a session's state when it ends.
type admission struct {
	listener.Admission
	inv *Inventory
}

func (a admission) RegisterSession(service string) error {
	user, id := splitService(service)
	err := a.Admission.RegisterSession(user)
	a.inv.pendingMu.Lock()
	delete(a.inv.pending, id)
	a.inv.pendingMu.Unlock()
	if err != nil {
		a.inv.states.Delete(id)
	} else {
		a.inv.stats.clients.Add(1)
	}
	return err
}

func (a admission) DeregisterSession(service string) error {
	user, id := splitService(service)
	a.inv.states.Delete(id)
	a.inv.stats.clients.Add(-1)
	return a.Admission.DeregisterSession(user)
}
