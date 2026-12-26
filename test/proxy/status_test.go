//go:build proxy

package proxy_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// The running proxy serves metrics, and "walpin status" shows the pin a write
// left behind and what it waits for.
func TestStatusAndMetrics(t *testing.T) {
	bin := os.Getenv("WALPIN_BIN")
	if bin == "" {
		t.Skip("WALPIN_BIN not set: run through test/proxy/run.sh")
	}
	e := setup(t)
	const addr, metrics = "127.0.0.1:16434", "127.0.0.1:16435"
	cmd := exec.Command(bin, "proxy", "-store", e.path, "-blue", blueDSN, "-green", greenDSN,
		"-tenants", "acme", "-listen", addr, "-percent", "0", "-metrics-listen", metrics)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); cmd.Wait() }()

	var c *pgx.Conn
	for {
		var err error
		c, err = pgx.Connect(e.ctx, fmt.Sprintf("postgres://postgres@%s/acme?sslmode=disable", addr))
		if err == nil {
			break
		}
		if e.ctx.Err() != nil {
			t.Fatalf("proxy never accepted: %v\n%s", err, out.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
	defer c.Close(e.ctx)
	// Stop replication blue -> green so that the write cannot be confirmed.
	if _, err := e.pools["green"].Exec(e.ctx, "ALTER SUBSCRIPTION from_blue DISABLE"); err != nil {
		t.Fatal(err)
	}
	// Later tests need it: the context of setup is over by cleanup time.
	t.Cleanup(func() {
		if _, err := e.pools["green"].Exec(context.Background(), "ALTER SUBSCRIPTION from_blue ENABLE"); err != nil {
			t.Error(err)
		}
	})
	// Whichever cluster the ramp picks, the write pins the tenant there; the
	// slot of the other cluster is the one that has to confirm.
	if _, err := c.Exec(e.ctx, "INSERT INTO customers VALUES ('statusT', 'x') ON CONFLICT (tenant) DO UPDATE SET address = 'x'"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := c.Exec(e.ctx, "SELECT count(*) FROM customers"); err != nil {
			t.Fatal(err)
		}
	}

	e.quiet(t)
	resp, err := http.Get("http://" + metrics + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	m := string(body)
	for _, want := range []string{"walpin_ramp_percent 0", "walpin_holders{state=\"live\"} 2", "walpin_pins_with_writes 1"} {
		if !strings.Contains(m, want+"\n") {
			t.Errorf("metrics lack %q:\n%s", want, m)
		}
	}
	// The first transaction on a server connection has no earlier WAL count to
	// compare with: it is "unknown", which is treated as a write. The four
	// transactions here may use one server connection or more, so the write
	// is counted as a write or among one or more unknown.
	if !regexp.MustCompile(`kind="(write|unknown)"} [1-9]`).MatchString(m) {
		t.Errorf("no write counted:\n%s", m)
	}
	if strings.Contains(m, "acme") {
		t.Errorf("metrics name a tenant:\n%s", m)
	}

	st, err := exec.Command(bin, "status", "-store", e.path, "-blue", blueDSN, "-green", greenDSN).CombinedOutput()
	if err != nil {
		t.Fatalf("status: %v\n%s", err, st)
	}
	s := string(st)
	for _, want := range []string{"acme", "waiting for the other cluster", "bytes", "live"} {
		if !strings.Contains(s, want) {
			t.Errorf("status lacks %q:\n%s", want, s)
		}
	}
	js, err := exec.Command(bin, "status", "-store", e.path, "-json").CombinedOutput()
	if err != nil || !strings.Contains(string(js), `"tenant": "acme"`) {
		t.Errorf("status -json: %v\n%s", err, js)
	}
	t.Logf("status:\n%s", s)
}
