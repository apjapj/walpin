package proxy

import (
	"slices"
	"strings"
	"testing"
)

func TestChanged(t *testing.T) {
	row := func(v ...string) string { return strings.Join(v, "\x1f") }
	before := make([]string, len(watched))
	after := slices.Clone(before)
	before[3] = "pg_catalog"
	if got := changed(row(before...), row(after...)); !slices.Equal(got, []string{"search_path"}) {
		t.Fatalf("got %v", got)
	}
	if got := changed("", row(after...)); got != nil {
		t.Fatalf("a short row: got %v", got)
	}
}

// A server without one of the settings must not fail the cleanup, nor shift the
// others along the row.
func TestWatchedValuesToleratesMissing(t *testing.T) {
	if got := strings.Count(watchedValues, "', true), '')"); got != len(watched) {
		t.Fatalf("%d of %d settings are read safely", got, len(watched))
	}
}

func TestStartupProblems(t *testing.T) {
	server := map[string]string{"client_encoding": "UTF8", "DateStyle": "ISO, MDY", "TimeZone": "Etc/UTC",
		"IntervalStyle": "postgres", "standard_conforming_strings": "on"}
	cases := []struct {
		name, value      string
		refused, differs bool
	}{
		{"user", "app", false, false},
		{"application_name", "anything", false, false},
		{"_pq_.something", "1", false, false},
		{"client_encoding", "utf-8", false, false},
		{"client_encoding", "UNICODE", false, false},
		{"client_encoding", "SQL_ASCII", false, false},
		{"client_encoding", "LATIN1", true, false},
		{"DateStyle", "ISO", false, false},
		{"datestyle", "ISO,MDY", false, false},
		{"DateStyle", "ISO, DMY", false, true},
		{"DateStyle", "SQL, DMY", true, false},
		{"client_encoding", "'utf-8'", false, false},
		{"options", "-cpg_proxy.priority=1", true, false},
		{"options", "-c pg_proxy.a=1\v-csearch_path=x", true, false},
		{"DateStyle", "German", true, false},
		{"extra_float_digits", "2", false, false},
		{"extra_float_digits", "0", true, false},
		{"standard_conforming_strings", "on", false, false},
		{"standard_conforming_strings", "off", true, false},
		{"TimeZone", "UTC", false, false},
		{"TimeZone", "Europe/Warsaw", false, true},
		{"options", "-c pg_proxy.priority=low", false, false},
		{"options", "-c%20statement_timeout=1", true, false},
		{"options", "-c pg_proxy.priority=low -c search_path=x", true, false},
		{"search_path", "x", true, false},
		{"default_transaction_isolation", "serializable", true, false},
		{"replication", "database", true, false},
	}
	for _, c := range cases {
		refused, differs := startupProblems(map[string]string{c.name: c.value}, server)
		if slices.Contains(refused, c.name) != c.refused || slices.Contains(differs, c.name) != c.differs {
			t.Errorf("%s=%q: refused %v, differs %v", c.name, c.value, refused, differs)
		}
	}
}
