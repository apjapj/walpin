package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apjapj/walpin/internal/pin/sqlite"
)

func TestStoreVersionAndUpgrade(t *testing.T) {
	t.Setenv("WALPIN_STORE", "")
	t.Setenv("WALPIN_STORE_DSN", "")
	path := filepath.Join(t.TempDir(), "pins")
	if err := sqlite.Init(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (int, string, string) {
		var out, errw bytes.Buffer
		return storeMain(args, &out, &errw), out.String(), errw.String()
	}
	if code, out, errs := run("version", "-store", path); code != 0 || !strings.Contains(out, "nothing to do") {
		t.Fatalf("version: %d %q %q", code, out, errs)
	}
	for _, args := range [][]string{{"upgrade", "-dry-run", "-store", path}, {"upgrade", "-store", path}} {
		if code, out, errs := run(args...); code != 0 || !strings.Contains(out, "nothing to do") {
			t.Fatalf("%v: %d %q %q", args, code, out, errs)
		}
	}
	for _, args := range [][]string{nil, {"downgrade"}, {"version"}, {"version", "-store", path, "-store-dsn", "x"}, {"version", "-dry-run", "-store", path}, {"upgrade", "-store", path, "extra"}} {
		if code, _, _ := run(args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if code, _, errs := run("version", "-store", filepath.Join(t.TempDir(), "none")); code != 1 || errs == "" {
		t.Fatalf("missing store: %d %q", code, errs)
	}
}
