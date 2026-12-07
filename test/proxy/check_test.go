//go:build proxy

package proxy_test

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/apjapj/walpin/internal/pin"
)

// walpin check passes on a correct pair of clusters, and names each of the
// mistakes it exists to catch.
func TestCheck(t *testing.T) {
	bin := os.Getenv("WALPIN_BIN")
	if bin == "" {
		t.Skip("WALPIN_BIN not set: run through test/proxy/run.sh")
	}
	e := setup(t)
	check := func(args ...string) (string, bool) {
		out, err := exec.Command(bin, append([]string{"check", "-blue", blueDSN, "-green", greenDSN}, args...)...).CombinedOutput()
		return string(out), err == nil
	}
	if out, ok := check(); !ok {
		t.Fatalf("a correct setup failed:\n%s", out)
	}
	exec1 := func(cluster, sql string) {
		t.Helper()
		if _, err := e.pools[pin.Cluster(cluster)].Exec(e.ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	for name, c := range map[string]struct {
		do, undo string
		on       string
		want     string
	}{
		"walpin schema published": {"CREATE PUBLICATION badpub FOR TABLES IN SCHEMA walpin", "DROP PUBLICATION badpub", "blue", "includes the walpin schema"},
		"origin any":              {"ALTER SUBSCRIPTION from_blue SET (origin = any)", "ALTER SUBSCRIPTION from_blue SET (origin = none)", "green", "must be none"},
		"subscription disabled":   {"ALTER SUBSCRIPTION from_blue DISABLE", "ALTER SUBSCRIPTION from_blue ENABLE", "green", "disabled"},
	} {
		t.Run(name, func(t *testing.T) {
			exec1(c.on, c.do)
			out, ok := check()
			exec1(c.on, c.undo)
			if !strings.Contains(out, c.want) {
				t.Fatalf("expected %q:\n%s", c.want, out)
			}
			if name != "subscription disabled" && ok {
				t.Fatalf("check passed:\n%s", out)
			}
		})
	}
	if out, ok := check("-blue-slot", "no_such_slot"); ok || !strings.Contains(out, `no replication slot "no_such_slot"`) {
		t.Fatalf("a wrong slot name was not caught:\n%s", out)
	}
	if out, ok := check(); !ok {
		t.Fatalf("setup not restored:\n%s", out)
	}
}
