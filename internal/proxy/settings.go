package proxy

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// A client's settings do not reach the server: PG Proxy does not forward those
// sent at login, and walpin resets those made later when the connection goes
// back to the pool. This file stops that from happening unnoticed.

// pgProxyOption is an option addressed to PG Proxy itself, not to the server.
// Spelled as PG Proxy reads them, with a printable value.
var pgProxyOption = regexp.MustCompile(`-c pg_proxy\.\w+=[!-~]+`)

// startupProblems sorts a client's startup parameters. refused are settings the
// client asked for and would not get; differs are ones that drivers send on
// their own and whose value does not match the clusters. apply holds the
// settings the proxy will apply to the client's transactions. server holds the
// clusters' parameter statuses.
func startupProblems(params, server map[string]string) (refused, differs []string, apply map[string]string) {
	apply = map[string]string{}
	fold := func(v string) string { return strings.ToUpper(strings.ReplaceAll(v, " ", "")) }
	// As PostgreSQL reads encoding names: letters and digits only. asyncpg
	// sends the name in quotes.
	encoding := func(v string) string {
		v = strings.Map(func(r rune) rune {
			if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, fold(v))
		if v == "UNICODE" {
			return "UTF8"
		}
		return v
	}
	zone := func(v string) string {
		switch v = fold(v); v {
		case "ETC/UTC", "GMT", "ETC/GMT":
			return "UTC"
		}
		return v
	}
	for name, value := range params {
		ok := false
		switch key := strings.ToLower(name); {
		case key == "user", key == "database", strings.HasPrefix(key, "_pq_."):
			ok = true
		case key == "options":
			var opts map[string]string
			if opts, ok = parseOptions(value); ok {
				for k, v := range opts {
					apply[k] = v
				}
			}
		case applicable[key] != nil:
			if ok = settingValue(key, value); ok {
				apply[key] = value
			}
		case key == "client_encoding":
			// SQL_ASCII asks for no conversion; psql sends it in the C locale.
			ok = encoding(value) == encoding(server["client_encoding"]) || encoding(value) == "SQLASCII"
		case key == "datestyle":
			// "ISO" matches "ISO, MDY": the part not given is left as it is.
			want, have := fold(value), fold(server["DateStyle"])
			ok = want == have || strings.HasPrefix(have, want+",")
			// lib/pq always sends "ISO, MDY" and allows nothing else, so an
			// ISO client on a DMY server is warned, not shut out.
			if !ok && strings.HasPrefix(want, "ISO,") && strings.HasPrefix(have, "ISO,") {
				differs = append(differs, name)
				ok = true
			}
		case key == "intervalstyle":
			ok = fold(value) == fold(server["IntervalStyle"])
		case key == "standard_conforming_strings":
			ok = fold(value) == fold(server["standard_conforming_strings"])
		case key == "extra_float_digits":
			// Every positive value prints floats the same way as the default.
			n, err := strconv.Atoi(value)
			ok = err == nil && n >= 1
		case key == "timezone":
			// Refusing would shut out any Java client in another zone.
			if zone(value) != zone(server["TimeZone"]) {
				differs = append(differs, name)
			}
			ok = true
		}
		if !ok {
			refused = append(refused, name)
		}
	}
	slices.Sort(refused)
	return refused, differs, apply
}

// onceLog says whether a subject is new. With a limit it gives up after that
// many, for subjects that clients choose.
type onceLog struct {
	limit int
	mu    sync.Mutex
	seen  map[string]bool
}

func (o *onceLog) first(subject string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.seen[subject] || o.limit > 0 && len(o.seen) >= o.limit {
		return false
	}
	if o.seen == nil {
		o.seen = map[string]bool{}
	}
	o.seen[subject] = true
	return true
}

func quoteNames(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = fmt.Sprintf("%.64q", n)
	}
	return strings.Join(q, ", ")
}

// ignored reports a setting that a client will not get, or did not keep.
func (i *Inventory) ignored(when int, tenant, name, why string) {
	i.stats.ignored[when].Add(1)
	// Session names are the watched ones, so only login names need a limit.
	log := &i.atLoginLog
	if when == inSession {
		log = &i.sessionLog
	}
	if log.first(why + "\x00" + tenant + "\x00" + name) {
		i.cfg.Logf("tenant %.64q: setting %.64q %s (logged once)", tenant, name, why)
	}
}

const (
	atLogin = iota
	inSession
)

// watched are the session settings worth reporting: those that change results,
// safety or timing. Reading all of pg_settings on every checkout cost more than
// a millisecond of database time; these cost far less.
var watched = []string{
	"default_transaction_isolation", "default_transaction_read_only", "default_transaction_deferrable",
	"search_path", "TimeZone", "DateStyle", "IntervalStyle", "client_encoding", "bytea_output",
	"statement_timeout", "lock_timeout", "transaction_timeout", "idle_in_transaction_session_timeout",
	"synchronous_commit", "work_mem", "application_name",
}

// watchedValues returns one row holding every watched value. It runs before and
// after the reset, and what differs is what the client had changed.
var watchedValues = func() string {
	cols := make([]string, len(watched))
	for i, n := range watched {
		// Not every version has every one, and a missing value must still
		// take its place in the row.
		cols[i] = "COALESCE(pg_catalog.current_setting('" + n + "', true), '')"
	}
	return "SELECT pg_catalog.concat_ws(pg_catalog.chr(31), " + strings.Join(cols, ", ") + ")"
}()

// changed names the watched settings whose values differ between two rows.
func changed(before, after string) (names []string) {
	b, a := strings.Split(before, "\x1f"), strings.Split(after, "\x1f")
	if len(b) != len(watched) || len(a) != len(watched) {
		return nil
	}
	for i, n := range watched {
		if b[i] != a[i] {
			names = append(names, n)
		}
	}
	return names
}
