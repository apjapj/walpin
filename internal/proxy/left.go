package proxy

import "strings"

// sessionKinds are the kinds of session state a client can leave on a
// connection that the proxy removes when the transaction ends. Each is a
// condition on the connection as it is after the transaction: an advisory lock
// still held then is a session lock, and a temporary table still there was not
// made ON COMMIT DROP.
var sessionKinds = []struct{ name, sql string }{
	{"temporary tables", "EXISTS (SELECT FROM pg_catalog.pg_class WHERE relnamespace = pg_catalog.pg_my_temp_schema() AND relpersistence = 't')"},
	{"session advisory locks", "EXISTS (SELECT FROM pg_catalog.pg_locks WHERE locktype = 'advisory' AND pid = pg_catalog.pg_backend_pid() AND granted)"},
	{"LISTEN", "EXISTS (SELECT FROM pg_catalog.pg_listening_channels())"},
	{"SQL PREPARE", "EXISTS (SELECT FROM pg_catalog.pg_prepared_statements WHERE from_sql)"},
	{"WITH HOLD cursors", "EXISTS (SELECT FROM pg_catalog.pg_cursors WHERE is_holdable)"},
}

// sessionLeft returns one row with a 1 or a 0 for each kind, in order. It asks
// the server, so it also sees what functions did, and it reports what is
// there, not what a statement might have done. It does not see sequence state
// (currval), which has no catalogue.
var sessionLeft = func() string {
	cols := make([]string, len(sessionKinds))
	for i, k := range sessionKinds {
		cols[i] = "CASE WHEN " + k.sql + " THEN '1' ELSE '0' END"
	}
	return "SELECT " + strings.Join(cols, " || ")
}()

// leftBehind counts what sessionLeft found and logs it once for each tenant
// and kind.
func (i *Inventory) leftBehind(tenant, row string) {
	if len(row) != len(sessionKinds) {
		return
	}
	for k, kind := range sessionKinds {
		if row[k] != '1' {
			continue
		}
		i.stats.sessionState[k].Add(1)
		if i.leftLog.first(tenant + "\x00" + kind.name) {
			i.cfg.Logf("tenant %.64q: a client left %s on its connection after a transaction; the proxy removed it, so the client's next transaction will not find it (logged once)", tenant, kind.name)
		}
	}
}
