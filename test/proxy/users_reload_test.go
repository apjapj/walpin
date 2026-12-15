//go:build proxy

package proxy_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5"
)

// SIGHUP rereads the auth file: new logins follow it, open connections stay, and
// a bad file changes nothing. "walpin status -tenant" shows that tenant only.
func TestReloadUsersAndStatusForOneTenant(t *testing.T) {
	e := setup(t)
	const addr = "127.0.0.1:16447"
	file := filepath.Join(t.TempDir(), "users.txt")
	write := func(s string) {
		if err := os.WriteFile(file, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`"app" "first password"` + "\n")
	p := start(t, "proxy", "-store", e.path, "-blue", blueDSN, "-green", greenDSN, "-tenants", "acme,globex",
		"-listen", addr, "-auth-file", file)
	p.waitLog(t, e.ctx, "proxy listening")
	connect := func(user, password, tenant string) (*pgx.Conn, error) {
		return pgx.Connect(e.ctx, dsn(user, password, addr, tenant, "disable", ""))
	}
	open, err := connect("app", "first password", "acme")
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close(e.ctx)
	hup := func(want string) {
		if err := p.cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		p.waitLog(t, e.ctx, want)
	}
	try := func(user, password string, works bool) {
		t.Helper()
		c, err := connect(user, password, "acme")
		if err == nil {
			c.Close(e.ctx)
		}
		if (err == nil) != works {
			t.Fatalf("%s with %q: works %v, error %v", user, password, works, err)
		}
	}

	write(`"app" "second password"` + "\n" + `"report" "third"` + "\n")
	hup("users reloaded: 2")
	try("app", "first password", false)
	try("app", "second password", true)
	try("report", "third", true)
	if _, err := open.Exec(e.ctx, "INSERT INTO customers VALUES ('reload', 'x') ON CONFLICT (tenant) DO UPDATE SET address = 'x'"); err != nil {
		t.Fatalf("the connection opened before the reload: %v", err)
	}

	write("")
	hup("tenants and users not changed")
	try("app", "second password", true)

	status := func(tenant string) string {
		out, err := exec.Command(os.Getenv("WALPIN_BIN"), "status", "-store", e.path, "-tenant", tenant, "-json").CombinedOutput()
		if err != nil {
			t.Fatalf("status: %v\n%s", err, out)
		}
		return string(out)
	}
	if got := status("acme"); !strings.Contains(got, `"tenant": "acme"`) {
		t.Fatalf("status for acme:\n%s", got)
	}
	if got := status("globex"); strings.Contains(got, `"tenant"`) {
		t.Fatalf("status for an unpinned tenant:\n%s", got)
	}
}
