// Package check looks at both clusters before a migration and reports setup
// mistakes that would otherwise show up later as stale reads or lost pins.
package check

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/pin"
)

// Level is how bad a finding is.
type Level int

const (
	OK Level = iota
	Warn
	Fail
)

func (l Level) String() string { return [...]string{"ok", "warning", "FAIL"}[l] }

// Result is one finding about one cluster.
type Result struct {
	Cluster pin.Cluster
	Level   Level
	Message string
}

// Querier is the part of a connection the checks use.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Slots names, for each cluster, the slot that the other cluster's subscription
// uses on it.
type Slots map[pin.Cluster]string

// guardFunctions are what deploy/sql/guard.sql installs.
var guardFunctions = []string{"await_idle", "enter", "fence", "guard", "leave", "reenter", "register"}

// Cluster runs every check against one cluster. It does not stop at the first
// problem.
func Cluster(ctx context.Context, cl pin.Cluster, q Querier, slot string) []Result {
	var out []Result
	add := func(l Level, format string, args ...any) {
		out = append(out, Result{cl, l, fmt.Sprintf(format, args...)})
	}
	column := func(sql string, args ...any) ([]string, error) {
		rows, err := q.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var vals []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				return nil, err
			}
			vals = append(vals, s)
		}
		return vals, rows.Err()
	}

	// Version: logical replication with origin filtering needs 16; read
	// detection in the proxy needs 18.
	var num int
	if v, err := column("SELECT current_setting('server_version_num')"); err != nil {
		add(Fail, "cannot query the cluster: %v", err)
		return out
	} else {
		fmt.Sscan(v[0], &num)
		switch {
		case num < 160000:
			add(Fail, "PostgreSQL %d is too old: subscriptions cannot filter by origin before 16", num/10000)
		case num < 180000:
			add(Warn, "PostgreSQL %d: works, but the proxy cannot tell reads from writes (needs 18), so reads extend pins", num/10000)
		default:
			add(OK, "PostgreSQL %d", num/10000)
		}
	}
	if v, err := column("SELECT current_setting('wal_level')"); err != nil {
		add(Fail, "wal_level: %v", err)
	} else if v[0] != "logical" {
		add(Fail, "wal_level is %q, must be logical", v[0])
	} else {
		add(OK, "wal_level is logical")
	}

	// The guard.
	have, err := column(`SELECT p.proname FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'walpin' ORDER BY 1`)
	switch {
	case err != nil:
		add(Fail, "guard functions: %v", err)
	default:
		set := map[string]bool{}
		for _, h := range have {
			set[h] = true
		}
		var missing []string
		for _, f := range guardFunctions {
			if !set[f] {
				missing = append(missing, f)
			}
		}
		if len(missing) == 1 && missing[0] == "reenter" {
			// The proxy works without it, calling walpin.enter every time.
			add(Warn, "the guard is older than 0.47.0 (no walpin.reenter): every transaction looks up its backend's record, which is slow with many connections; run deploy/sql/guard.sql again")
		} else if len(missing) > 0 {
			add(Fail, "the guard is not installed (missing walpin.%s): run deploy/sql/guard.sql", strings.Join(missing, ", walpin."))
		} else {
			add(OK, "guard installed")
		}
	}

	if v, err := column("SELECT (to_regclass('walpin.backends') IS NOT NULL)::text"); err != nil {
		add(Fail, "guard tables: %v", err)
	} else if v[0] != "true" {
		add(Fail, "the guard is out of date (no walpin.backends): run deploy/sql/guard.sql again")
	}
	if v, err := column("SELECT (to_regclass('walpin.store') IS NOT NULL)::text"); err != nil {
		add(Fail, "guard tables: %v", err)
	} else if v[0] != "true" {
		add(Fail, "the guard is out of date (no walpin.store): run deploy/sql/guard.sql and its grants again")
	}
	// A prepared transaction outlives its backend, which the reaper cannot see.
	if v, err := column("SELECT current_setting('max_prepared_transactions')"); err != nil {
		add(Fail, "max_prepared_transactions: %v", err)
	} else if v[0] != "0" {
		add(Fail, "max_prepared_transactions is %s, must be 0: a prepared transaction can commit after a dead proxy is reaped", v[0])
	} else {
		add(OK, "prepared transactions are disabled")
	}

	// The walpin schema must never replicate: a fence or holder row arriving
	// from the other cluster would corrupt this one's view of its own proxies.
	pubs, err := column("SELECT pubname FROM pg_publication ORDER BY 1")
	switch {
	case err != nil:
		add(Fail, "publications: %v", err)
	case len(pubs) == 0:
		add(Fail, "no publication: nothing is replicated to the other cluster")
	default:
		bad, err := column("SELECT DISTINCT pubname FROM pg_publication_tables WHERE schemaname = 'walpin' ORDER BY 1")
		switch {
		case err != nil:
			add(Fail, "publication contents: %v", err)
		case len(bad) > 0:
			add(Fail, "publication %s includes the walpin schema, which must never be replicated", strings.Join(bad, ", "))
		default:
			add(OK, "publication %s does not include the walpin schema", strings.Join(pubs, ", "))
		}
	}

	// This cluster subscribes to the other. Without origin = none a change
	// would bounce between them for ever.
	// Before 16 there is no origin to read; the version line has said why.
	if num >= 160000 {
		subs, err := column(`SELECT subname || ' ' || suborigin || ' ' || subenabled::text FROM pg_subscription
		WHERE subdbid = (SELECT oid FROM pg_database WHERE datname = current_database()) ORDER BY 1`)
		switch {
		case err != nil:
			add(Fail, "subscriptions: %v", err)
		case len(subs) == 0:
			add(Fail, "no subscription: this cluster does not receive the other's changes")
		default:
			for _, s := range subs {
				f := strings.Fields(s)
				switch {
				case f[1] != "none":
					add(Fail, "subscription %s has origin = %s; must be none, or changes loop between the clusters", f[0], f[1])
				case f[2] != "true":
					add(Warn, "subscription %s is disabled: the other cluster's changes do not arrive", f[0])
				default:
					add(OK, "subscription %s: origin = none, enabled", f[0])
				}
			}
		}
	}

	// The slot the other cluster's subscription uses on this one; release
	// reads its confirmed position.
	slots, err := column("SELECT active::text || ' ' || coalesce(confirmed_flush_lsn::text, '-') FROM pg_replication_slots WHERE slot_name = $1", slot)
	switch {
	case err != nil:
		add(Fail, "replication slot: %v", err)
	case len(slots) == 0:
		add(Fail, "no replication slot %q: pins on this cluster could never be released (use -blue-slot or -green-slot if it is named differently)", slot)
	case strings.HasPrefix(slots[0], "false"):
		add(Warn, "slot %q exists but is not active: the other cluster is not connected to it", slot)
	case strings.HasSuffix(slots[0], " -"):
		add(Warn, "slot %q has no confirmed position yet", slot)
	default:
		add(OK, "slot %q is active", slot)
	}
	return out
}

// ProxyRole checks that clients, whose SQL runs as the proxy's role, cannot use
// that role against the guard. It expects the grants in deploy/sql/guard.sql.
func ProxyRole(ctx context.Context, cl pin.Cluster, q Querier, role string) []Result {
	result := func(l Level, format string, args ...any) []Result {
		return []Result{{cl, l, fmt.Sprintf(format, args...)}}
	}
	rows, err := q.Query(ctx, proxyRoleSQL, role)
	if err != nil {
		return result(Fail, "proxy role %q: %v", role, err)
	}
	problems, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return result(Fail, "proxy role %q: %v", role, err)
	}
	if len(problems) > 0 {
		return result(Fail, "proxy role %q %s", role, strings.Join(problems, "; "))
	}
	return result(OK, "proxy role %q cannot interfere with the guard", role)
}

// proxyRoleSQL returns one row per problem. It looks at the role and at every
// role it is a member of, since a client can SET ROLE to those.
const proxyRoleSQL = `
WITH r AS (SELECT oid FROM pg_roles WHERE rolname = $1),
     m AS (SELECT g.* FROM pg_roles g, r WHERE pg_has_role(r.oid, g.oid, 'MEMBER')),
     t AS (SELECT c.oid, c.relname, c.relowner FROM pg_class c
           WHERE c.oid IN (to_regclass('walpin.holders'), to_regclass('walpin.backends')))
SELECT 'does not exist' WHERE NOT EXISTS (SELECT 1 FROM r)
UNION ALL
SELECT 'is or can become a superuser or CREATEROLE role'
WHERE EXISTS (SELECT 1 FROM m WHERE rolsuper OR rolcreaterole)
UNION ALL
SELECT 'owns or can become the owner of the walpin schema or its tables'
WHERE EXISTS (SELECT 1 FROM m WHERE m.oid IN (SELECT relowner FROM t)
              OR m.oid IN (SELECT nspowner FROM pg_namespace WHERE nspname = 'walpin'))
UNION ALL
SELECT 'may change or remove rows of walpin.' || t.relname
FROM t WHERE EXISTS (SELECT 1 FROM m WHERE has_table_privilege(m.oid, t.oid, 'UPDATE, DELETE, TRUNCATE')
                     OR has_any_column_privilege(m.oid, t.oid, 'UPDATE'))
UNION ALL
SELECT 'lacks SELECT or INSERT on walpin.' || t.relname
FROM t, r WHERE NOT (has_table_privilege(r.oid, t.oid, 'SELECT') AND has_table_privilege(r.oid, t.oid, 'INSERT'))
UNION ALL
SELECT 'may write walpin.store'
WHERE EXISTS (SELECT 1 FROM m WHERE has_table_privilege(m.oid, to_regclass('walpin.store'), 'INSERT, UPDATE, DELETE, TRUNCATE')
              OR has_any_column_privilege(m.oid, to_regclass('walpin.store'), 'INSERT, UPDATE'))
UNION ALL
SELECT 'lacks SELECT on walpin.store'
FROM r WHERE NOT has_table_privilege(r.oid, to_regclass('walpin.store'), 'SELECT')`

// RunnerRole checks the role the runner connects as: it must have the grants
// of deploy/sql/roles.sql, and must not be a role that can do everything, since
// then nothing limits a runner that is misconfigured or taken over.
func RunnerRole(ctx context.Context, cl pin.Cluster, q Querier, role string) []Result {
	result := func(l Level, format string, args ...any) []Result {
		return []Result{{cl, l, fmt.Sprintf(format, args...)}}
	}
	rows, err := q.Query(ctx, runnerRoleSQL, role)
	if err != nil {
		return result(Fail, "runner role %q: %v", role, err)
	}
	problems, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return result(Fail, "runner role %q: %v", role, err)
	}
	var fails, warns []string
	for _, p := range problems {
		if w, ok := strings.CutPrefix(p, "warn:"); ok {
			warns = append(warns, w)
		} else {
			fails = append(fails, p)
		}
	}
	var out []Result
	if len(fails) > 0 {
		out = append(out, result(Fail, "runner role %q %s", role, strings.Join(fails, "; "))...)
	}
	if len(warns) > 0 {
		out = append(out, result(Warn, "runner role %q %s", role, strings.Join(warns, "; "))...)
	}
	if len(out) == 0 {
		return result(OK, "runner role %q has the grants it needs and no more", role)
	}
	return out
}

const runnerRoleSQL = `
WITH r AS (SELECT oid FROM pg_roles WHERE rolname = $1),
     m AS (SELECT g.* FROM pg_roles g, r WHERE pg_has_role(r.oid, g.oid, 'MEMBER')),
     need(tab, priv) AS (VALUES ('walpin.holders', 'SELECT'), ('walpin.holders', 'INSERT'), ('walpin.holders', 'UPDATE'),
                                ('walpin.backends', 'SELECT'),
                                ('walpin.store', 'SELECT'), ('walpin.store', 'INSERT'), ('walpin.store', 'UPDATE'))
SELECT 'does not exist' WHERE NOT EXISTS (SELECT 1 FROM r)
UNION ALL
SELECT 'is or can become a superuser or CREATEROLE role'
WHERE EXISTS (SELECT 1 FROM m WHERE rolsuper OR rolcreaterole)
UNION ALL
SELECT 'owns or can become the owner of the walpin schema or its tables'
WHERE EXISTS (SELECT 1 FROM m WHERE m.oid IN (SELECT nspowner FROM pg_namespace WHERE nspname = 'walpin')
              OR m.oid IN (SELECT c.relowner FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'walpin'))
UNION ALL
SELECT 'lacks ' || string_agg(need.priv, ', ') || ' on ' || need.tab
FROM need, r WHERE to_regclass(need.tab) IS NOT NULL AND NOT has_table_privilege(r.oid, to_regclass(need.tab), need.priv)
GROUP BY need.tab
UNION ALL
SELECT 'warn:lacks DELETE on walpin.backends: records of backends that have exited are not removed'
FROM r WHERE to_regclass('walpin.backends') IS NOT NULL AND NOT has_table_privilege(r.oid, to_regclass('walpin.backends'), 'DELETE')`

// RoleExtras warns about what a walpin role has beyond its job: objects it
// owns outside the walpin schema, and attributes that reach past its grants.
// kind is "proxy" or "runner". Clients' SQL runs as the proxy's role, so what
// that role owns they can change or drop; and deploy/sql/cleanup.sql refuses to
// drop a role that owns anything.
func RoleExtras(ctx context.Context, cl pin.Cluster, q Querier, kind, role string) []Result {
	rows, err := q.Query(ctx, roleExtrasSQL, role)
	if err != nil {
		return []Result{{cl, Warn, fmt.Sprintf("%s role %q: what it owns could not be read: %v", kind, role, err)}}
	}
	extras, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return []Result{{cl, Warn, fmt.Sprintf("%s role %q: what it owns could not be read: %v", kind, role, err)}}
	}
	var out []Result
	for _, e := range extras {
		out = append(out, Result{cl, Warn, fmt.Sprintf("%s role %q %s", kind, role, e)})
	}
	return out
}

const roleExtrasSQL = `
WITH r AS (SELECT * FROM pg_roles WHERE rolname = $1),
     owned AS (SELECT c.oid::regclass::text AS name FROM pg_class c JOIN r ON r.oid = c.relowner
                 JOIN pg_namespace n ON n.oid = c.relnamespace
                WHERE n.nspname <> 'walpin' AND c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f')
               UNION ALL
               SELECT p.oid::regproc::text FROM pg_proc p JOIN r ON r.oid = p.proowner
                 JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname <> 'walpin'
               UNION ALL
               SELECT 'schema ' || s.nspname FROM pg_namespace s JOIN r ON r.oid = s.nspowner WHERE s.nspname <> 'walpin')
SELECT 'owns ' || count(*) || ' objects in this database (' || (SELECT string_agg(name, ', ') FROM (SELECT name FROM owned ORDER BY name LIMIT 3) x)
       || CASE WHEN count(*) > 3 THEN ', ...' ELSE '' END
       || '): a walpin role should own nothing, and cleanup.sql will not drop it'
FROM owned HAVING count(*) > 0
UNION ALL
SELECT 'has ' || concat_ws(', ', CASE WHEN rolreplication THEN 'REPLICATION' END, CASE WHEN rolbypassrls THEN 'BYPASSRLS' END,
                           CASE WHEN rolcreatedb THEN 'CREATEDB' END) || ', which walpin does not need'
FROM r WHERE rolreplication OR rolbypassrls OR rolcreatedb`

// Worst returns the most serious level among results.
func Worst(rs []Result) Level {
	w := OK
	for _, r := range rs {
		if r.Level > w {
			w = r.Level
		}
	}
	return w
}
