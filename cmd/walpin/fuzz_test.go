package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A tenants file names the databases clients may use: no name that comes out
// is empty, holds a separator, or appears twice.
func FuzzReadTenants(f *testing.F) {
	for _, s := range []string{"", "acme\nglobex\n", "a, b,,c\n# x\n", "a b", "a#b", "a\r\nb", "\xff\n", "a,a\na"} {
		f.Add(s)
	}
	dir := f.TempDir()
	f.Fuzz(func(t *testing.T, s string) {
		path := filepath.Join(dir, "tenants")
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		names, err := readTenants(path)
		if err != nil {
			return
		}
		seen := map[string]bool{}
		for _, n := range names {
			if n == "" || strings.ContainsAny(n, " \t#,\n\r") || seen[n] {
				t.Fatalf("%q: name %q", s, n)
			}
			seen[n] = true
		}
	})
}

// A size is never negative and never wraps round.
func FuzzParseBytes(f *testing.F) {
	for _, s := range []string{"0", "500000", "512MiB", "1GiB", "1.5 GiB", "-1", "NaN", "Inf", "1e30", "9999999TiB", "0x10", "", "MiB"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		n, err := parseBytes(s)
		if err == nil && n < 0 {
			t.Fatalf("%q: %d", s, n)
		}
	})
}
