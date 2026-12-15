package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReadTenants(t *testing.T) {
	read := func(s string) ([]string, error) {
		p := filepath.Join(t.TempDir(), "tenants")
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return readTenants(p)
	}
	got, err := read("# customers\n\nacme\n  globex, initech,\nacme\r\n")
	if err != nil || !slices.Equal(got, []string{"acme", "globex", "initech"}) {
		t.Fatalf("got %v, %v", got, err)
	}
	for _, bad := range []string{"", "# nothing\n", "acme # main\n", "two words\n"} {
		if got, err := read(bad); err == nil {
			t.Errorf("%q: accepted as %v", bad, got)
		}
	}
	// Far more than one argument may hold.
	var b strings.Builder
	for i := range 100000 {
		fmt.Fprintf(&b, "t%06d\n", i)
	}
	if got, err := read(b.String()); err != nil || len(got) != 100000 {
		t.Fatalf("%d names, %v", len(got), err)
	}
}
