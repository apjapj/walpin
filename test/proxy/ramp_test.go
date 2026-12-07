//go:build proxy

package proxy_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/pin"
)

// The ramp changes while the proxy runs: edit the file, send SIGHUP, and the
// next unpinned transaction goes where the new ramp says. A bad file changes
// nothing. A connection that is already open keeps working throughout.
func TestRampReload(t *testing.T) {
	bin := os.Getenv("WALPIN_BIN")
	if bin == "" {
		t.Skip("WALPIN_BIN not set: run through test/proxy/run.sh")
	}
	e := setup(t)
	file := filepath.Join(t.TempDir(), "ramp")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("0\n")
	const addr = "127.0.0.1:16433"
	cmd := exec.Command(bin, "proxy", "-store", e.path, "-blue", blueDSN, "-green", greenDSN,
		"-tenants", "acme", "-listen", addr, "-percent-file", file)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); cmd.Wait() }()
	hup := func() {
		t.Helper()
		if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
	}
	waitLog := func(want string) {
		t.Helper()
		for !strings.Contains(out.String(), want) {
			if e.ctx.Err() != nil {
				t.Fatalf("never logged %q:\n%s", want, out.String())
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	var open *pgx.Conn
	for {
		var err error
		open, err = pgx.Connect(e.ctx, fmt.Sprintf("postgres://postgres@%s/acme?sslmode=disable", addr))
		if err == nil {
			break
		}
		if e.ctx.Err() != nil {
			t.Fatalf("proxy never accepted: %v\n%s", err, out.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
	defer open.Close(e.ctx)

	blue, green := e.scalar(pin.Blue, "SELECT inet_server_addr()::text"), e.scalar(pin.Green, "SELECT inet_server_addr()::text")
	// served says where the next transaction runs, once the tenant is unpinned.
	served := func() string {
		t.Helper()
		if _, err := e.store.Release(e.ctx, pin.Blue, ^pin.LSN(0)>>1); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.Release(e.ctx, pin.Green, ^pin.LSN(0)>>1); err != nil {
			t.Fatal(err)
		}
		var host string
		if err := open.QueryRow(e.ctx, "SELECT inet_server_addr()::text").Scan(&host); err != nil {
			t.Fatal(err)
		}
		return host
	}
	if got := served(); got != blue {
		t.Fatalf("at 0%% served from %s, want blue %s", got, blue)
	}

	write("100\n")
	hup()
	waitLog("ramp 0% -> 100%")
	if got := served(); got != green {
		t.Fatalf("after reload to 100%% served from %s, want green %s", got, green)
	}

	for _, bad := range []string{"", "lots", "101"} {
		write(bad)
		hup()
		waitLog("ramp not changed, still 100%")
		out.Reset()
		if got := served(); got != green {
			t.Fatalf("a bad file (%q) moved the ramp: served from %s", bad, got)
		}
	}

	write("0\n")
	hup()
	waitLog("ramp 100% -> 0%")
	if got := served(); got != blue {
		t.Fatalf("back at 0%% served from %s, want blue %s", got, blue)
	}
	t.Log("ramp moved 0 -> 100 -> 0 by SIGHUP on one open connection; bad files changed nothing")
}

// Named tenants can be fixed to a cluster whatever the percentage says: a canary
// on green while everyone else is on blue, and a holdout on blue at 100%.
func TestRampOverrides(t *testing.T) {
	bin := os.Getenv("WALPIN_BIN")
	if bin == "" {
		t.Skip("WALPIN_BIN not set: run through test/proxy/run.sh")
	}
	e := setup(t)
	file := filepath.Join(t.TempDir(), "ramp")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("0\ncanary = green\ntypo = blue\n")
	const addr = "127.0.0.1:16446"
	p := start(t, "proxy", "-store", e.path, "-blue", blueDSN, "-green", greenDSN,
		"-tenants", "canary,holdout,other", "-listen", addr, "-percent-file", file)
	conns := map[string]*pgx.Conn{}
	for _, tn := range []string{"canary", "holdout", "other"} {
		conns[tn] = connectWhenUp(t, e, addr, tn)
	}
	if !strings.Contains(p.log(), `fixes "typo", which is not in -tenants`) {
		t.Errorf("a tenant name that is not served was not reported:\n%s", p.log())
	}
	blue, green := e.scalar(pin.Blue, "SELECT inet_server_addr()::text"), e.scalar(pin.Green, "SELECT inet_server_addr()::text")
	served := func(tn string) string {
		t.Helper()
		for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
			if _, err := e.store.Release(e.ctx, c, ^pin.LSN(0)>>1); err != nil {
				t.Fatal(err)
			}
		}
		var host string
		if err := conns[tn].QueryRow(e.ctx, "SELECT inet_server_addr()::text").Scan(&host); err != nil {
			t.Fatal(err)
		}
		return host
	}
	check := func(phase string, want map[string]string) {
		t.Helper()
		for tn, w := range want {
			if got := served(tn); got != w {
				t.Fatalf("%s: %s served from %s, want %s", phase, tn, got, w)
			}
		}
	}
	check("0% with a canary", map[string]string{"canary": green, "holdout": blue, "other": blue})
	write("100\nholdout = blue\n")
	p.cmd.Process.Signal(syscall.SIGHUP)
	p.waitLog(t, e.ctx, "ramp 0% -> 100%")
	check("100% with a holdout", map[string]string{"canary": green, "holdout": blue, "other": green})
	write("100\nholdout = purple\n")
	p.cmd.Process.Signal(syscall.SIGHUP)
	p.waitLog(t, e.ctx, "ramp not changed")
	check("after a bad file", map[string]string{"holdout": blue, "other": green})
}
