package proxy

import (
	"strings"
	"testing"
)

// The auth file decides who may log in. Whatever is in it, a user that comes
// out has a name and a secret, appears once, and no error quotes the file.
func FuzzParseAuthFile(f *testing.F) {
	for _, s := range []string{
		"", "\"app\" \"secret\"\n", "\"a\"\"b\" \"p\"\"q\" trailing\n", "; comment\n\"app\" \"x\"",
		";walpin: \"app\" tenants=acme,globex\n\"app\" \"x\"\n", "\"app\" \"md5d41d8cd98f00b204e9800998ecf8427e\"",
		"\"app\" \"SCRAM-SHA-256$4096:c2FsdA==$a2V5:a2V5\"", "\"app\"", "app secret", "\"\" \"x\"", "\"app\" \"\"",
		"\"a\" \"x\"\n\"a\" \"y\"", ";walpin: \"nobody\" tenants=a", ";walpin: \"a\" tenants=", "\"a\" \"x\x00\"",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		users, err := ParseAuthFile(strings.NewReader(s))
		if err != nil {
			// Errors name the line, never its contents: a secret must not reach a log.
			for _, line := range strings.Split(s, "\n") {
				if q := strings.TrimSpace(line); len(q) >= 12 && strings.Contains(err.Error(), q) {
					t.Fatalf("the error quotes the file: %v", err)
				}
			}
			return
		}
		seen := map[string]bool{}
		for _, u := range users {
			if u.Name == "" {
				t.Fatalf("%q: a user without a name", s)
			}
			if seen[u.Name] {
				t.Fatalf("%q: user %q twice", s, u.Name)
			}
			seen[u.Name] = true
			for _, tn := range u.Tenants {
				if tn == "" {
					t.Fatalf("%q: user %q may reach a tenant without a name", s, u.Name)
				}
			}
		}
	})
}

// A client's options string: what parseOptions accepts is only settings the
// proxy applies, with values it can quote.
func FuzzParseOptions(f *testing.F) {
	for _, s := range []string{"", "-c search_path=app", "-csearch_path=app --statement-timeout=5s", "-c", "-c x", "--work_mem=1MB -c TimeZone=UTC", "-c search_path=a\\ b", "%2Dc%20work_mem%3D1MB", "-c work_mem='", "%zz", "-c a=b=c"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		apply, ok := parseOptions(s)
		if !ok {
			return
		}
		for name, value := range apply {
			if !settingValue(name, value) {
				t.Fatalf("%q: accepted %s=%q", s, name, value)
			}
		}
		st := &state{}
		st.set(apply)
		_ = st.statement()
	})
}
