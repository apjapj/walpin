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
		{"options", "-c pg_proxy.a=1\v-cwork_mem=x", true, false},
		{"DateStyle", "German", true, false},
		{"extra_float_digits", "2", false, false},
		{"extra_float_digits", "0", true, false},
		{"standard_conforming_strings", "on", false, false},
		{"standard_conforming_strings", "off", true, false},
		{"TimeZone", "UTC", false, false},
		{"TimeZone", "Europe/Warsaw", false, true},
		{"options", "-c pg_proxy.priority=low", false, false},
		{"options", "-c%20statement_timeout=1", false, false},
		{"options", "-c pg_proxy.priority=low -c search_path=x", false, false},
		{"options", "-c work_mem=1MB", true, false},
		{"options", "-c statement_timeout=soon", true, false},
		{"search_path", "x", false, false},
		{"statement_timeout", "5s", false, false},
		{"statement_timeout", "5 parsecs", true, false},
		{"default_transaction_isolation", "serializable", false, false},
		{"default_transaction_isolation", "chaos", true, false},
		{"work_mem", "1MB", true, false},
		{"replication", "database", true, false},
	}
	for _, c := range cases {
		refused, differs, _ := startupProblems(map[string]string{c.name: c.value}, server)
		if slices.Contains(refused, c.name) != c.refused || slices.Contains(differs, c.name) != c.differs {
			t.Errorf("%s=%q: refused %v, differs %v", c.name, c.value, refused, differs)
		}
	}
}

func TestParseOptions(t *testing.T) {
	good := map[string]map[string]string{
		"":                       {},
		"-c search_path=a,b":     {"search_path": "a,b"},
		"-csearch_path=a":        {"search_path": "a"},
		"--statement-timeout=5s": {"statement_timeout": "5s"},
		`-c search_path=a\ b`:    {"search_path": "a b"},
		"-c default_transaction_isolation=SERIALIZABLE -c lock_timeout=100": {"default_transaction_isolation": "SERIALIZABLE", "lock_timeout": "100"},
		"-c pg_proxy.priority=low -c application_name=x":                    {"application_name": "x"},
	}
	for in, want := range good {
		got, ok := parseOptions(in)
		if !ok || len(got) != len(want) {
			t.Errorf("%q: got %v %v, want %v", in, got, ok, want)
			continue
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("%q: %s = %q, want %q", in, k, got[k], v)
			}
		}
	}
	for _, in := range []string{"-c work_mem=1MB", "-c search_path", "-c", "stray", "-c statement_timeout=$walpin$", "-c lock_timeout=1;DROP"} {
		if got, ok := parseOptions(in); ok {
			t.Errorf("%q accepted as %v", in, got)
		}
	}
}

func TestStateStatement(t *testing.T) {
	var s *state
	if s.statement() != "" {
		t.Fatal("a missing state applies something")
	}
	s = &state{}
	s.set(map[string]string{"statement_timeout": "5s", "search_path": "tenant, public"})
	want := "SELECT pg_catalog.set_config('search_path', $walpin$tenant, public$walpin$, false), pg_catalog.set_config('statement_timeout', $walpin$5s$walpin$, false)"
	if got := s.statement(); got != want {
		t.Fatalf("got %s", got)
	}
	// A later change replaces the login's value; an empty one changes nothing.
	s.set(map[string]string{"search_path": "other"})
	s.set(nil)
	if got := s.statement(); !strings.Contains(got, "$walpin$other$walpin$") || !strings.Contains(got, "statement_timeout") {
		t.Fatalf("got %s", got)
	}
}

func TestLearn(t *testing.T) {
	row := func(m map[string]string) string {
		v := make([]string, len(watched))
		for i, n := range watched {
			v[i] = m[n]
			if v[i] == "" {
				v[i] = "x"
			}
		}
		return strings.Join(v, "\x1f")
	}
	s := &state{}
	kept, other := s.learn(row(nil), row(map[string]string{
		"default_transaction_isolation": "serializable", "search_path": "a, b", "work_mem": "1MB", "statement_timeout": "",
	}))
	if kept["default_transaction_isolation"] != "serializable" || kept["search_path"] != "a, b" || len(kept) != 2 {
		t.Fatalf("kept %v", kept)
	}
	if !slices.Equal(other, []string{"work_mem"}) {
		t.Fatalf("other %v", other)
	}
}

// Every setting that is applied is also watched, or a client's change to it
// would go unseen.
func TestApplicableAreWatched(t *testing.T) {
	for _, n := range applicableNames {
		if !slices.Contains(watched, n) {
			t.Errorf("%s is applied but not watched", n)
		}
	}
}
