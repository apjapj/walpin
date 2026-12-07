//go:build proxy

package proxy_test

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
)

// A cluster refuses a proxy that its store still accepts. The proxy cannot
// recover by itself, so it must exit with an error for something to restart it.
func TestProxyRefusedByAClusterExits(t *testing.T) {
	bin := os.Getenv("WALPIN_BIN")
	if bin == "" {
		t.Skip("WALPIN_BIN not set: run through test/proxy/run.sh")
	}
	e := setup(t)
	const addr = "127.0.0.1:16452"
	var out strings.Builder
	// A long lease: the store has no say within this test.
	cmd := exec.Command(bin, "proxy", "-store", e.path, "-blue", blueDSN, "-green", greenDSN,
		"-tenants", "acme", "-listen", addr, "-lease-ttl", "10m")
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer cmd.Process.Kill()
	c := connectWhenUp(t, e, addr, "acme")
	if _, err := c.Exec(e.ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	// A client that stays connected and silent must not keep the proxy alive.
	idle := connectWhenUp(t, e, addr, "acme")
	if _, err := idle.Exec(e.ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pools[pin.Blue].Exec(e.ctx, "UPDATE walpin.holders SET fenced = true"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(e.ctx, "SELECT 1"); err == nil {
		t.Fatal("a fenced proxy still ran a statement")
	}
	select {
	case err := <-done:
		// It runs as a superuser here, which it must have warned about.
		if !strings.Contains(out.String(), "warning: blue: proxy role \"postgres\"") {
			t.Fatalf("no warning about the role:\n%s", out.String())
		}
		if err == nil || !strings.Contains(out.String(), "blue says this proxy is fenced") {
			t.Fatalf("exit %v:\n%s", err, out.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("the proxy kept running:\n%s", out.String())
	}
}
