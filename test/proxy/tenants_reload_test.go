//go:build proxy

package proxy_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5"
)

// SIGHUP rereads the tenants file: a new tenant can connect, a removed one
// cannot, open connections stay, and a bad file changes nothing.
func TestReloadTenants(t *testing.T) {
	e := setup(t)
	const addr = "127.0.0.1:16449"
	dir := t.TempDir()
	tenants, users := filepath.Join(dir, "tenants"), filepath.Join(dir, "users.txt")
	write := func(path, s string) {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(tenants, "acme\n")
	write(users, `"app" "pw"`+"\n")
	p := start(t, "proxy", "-store", e.path, "-blue", blueDSN, "-green", greenDSN, "-tenants-file", tenants,
		"-listen", addr, "-auth-file", users)
	p.waitLog(t, e.ctx, "proxy listening")
	connect := func(tenant string) (*pgx.Conn, error) {
		return pgx.Connect(e.ctx, dsn("app", "pw", addr, tenant, "disable", ""))
	}
	works := func(tenant string, want bool) {
		t.Helper()
		c, err := connect(tenant)
		if err == nil {
			_, err = c.Exec(e.ctx, "SELECT 1")
			c.Close(e.ctx)
		}
		if (err == nil) != want {
			t.Fatalf("%s: works %v, error %v", tenant, want, err)
		}
	}
	hup := func(want string) {
		t.Helper()
		if err := p.cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		p.waitLog(t, e.ctx, want)
	}
	works("acme", true)
	works("globex", false)
	open, err := connect("acme")
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close(e.ctx)

	write(tenants, "acme\nglobex\n")
	hup("tenants reloaded: 2")
	works("globex", true)

	write(tenants, "globex\n")
	hup("tenants reloaded: 1")
	works("acme", false)
	works("globex", true)
	if _, err := open.Exec(e.ctx, "SELECT 1"); err != nil {
		t.Fatalf("the connection opened before its tenant was removed: %v", err)
	}

	write(tenants, "")
	hup("tenants and users not changed")
	works("globex", true)

	// A user limited to a tenant that is not listed stops both files.
	write(tenants, "acme\n")
	write(users, `"app" "pw"`+"\n"+`;walpin: "app" tenants=globex`+"\n")
	hup("which is not in -tenants")
	works("globex", true)
	works("acme", false)
}
