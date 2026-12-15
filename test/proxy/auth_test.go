//go:build proxy

package proxy_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/apjapj/walpin/internal/proxy"
)

// selfSigned makes a certificate for 127.0.0.1 and returns it with its PEM file.
func selfSigned(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "walpin test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, path
}

func dsn(user, password, addr, db, sslmode, ca string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(user, password), Host: addr, Path: "/" + db,
		RawQuery: url.Values{"sslmode": {sslmode}, "sslrootcert": {ca}}.Encode()}
	return u.String()
}

func TestLoginAndTLS(t *testing.T) {
	e := setup(t)
	users, err := proxy.ParseAuthFile(strings.NewReader("\"app\" \"correct horse\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	cert, ca := selfSigned(t)
	addr := e.startProxy(t, func(o *proxy.Options) {
		o.Users = users
		o.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	})
	try := func(user, password, sslmode string) error {
		c, err := pgx.Connect(e.ctx, dsn(user, password, addr, "acme", sslmode, ca))
		if err != nil {
			return err
		}
		defer c.Close(e.ctx)
		var one int
		return c.QueryRow(e.ctx, "SELECT 1").Scan(&one)
	}
	if err := try("app", "correct horse", "verify-full"); err != nil {
		t.Fatalf("good login over TLS, certificate verified: %v", err)
	}
	t.Log("login with the right password over verified TLS works")
	if err := try("app", "wrong", "verify-full"); err == nil {
		t.Fatal("wrong password accepted")
	}
	if err := try("nobody", "correct horse", "verify-full"); err == nil {
		t.Fatal("unknown user accepted")
	}
	// The proxy's own backend role is not a login.
	if err := try("postgres", "", "verify-full"); err == nil {
		t.Fatal("the backend role logged in without a password")
	}
	if err := try("app", "correct horse", "disable"); err == nil {
		t.Fatal("plaintext connection accepted while TLS is required")
	}
	t.Log("wrong password, unknown user, backend role and plaintext are all refused")

	// Another tenant name is not a database here.
	c, err := pgx.Connect(e.ctx, dsn("app", "correct horse", addr, "other", "verify-full", ca))
	if err == nil {
		c.Close(e.ctx)
		t.Fatal("unknown tenant accepted")
	}
}

// A user may be limited to some tenants, in a line that PgBouncer reads as a
// comment. Other tenants are refused at login, after the password is checked,
// with an error that names the tenant. The file is reread on SIGHUP.
func TestTenantAllowlist(t *testing.T) {
	e := setup(t)
	const addr, metrics = "127.0.0.1:16448", "127.0.0.1:16449"
	file := filepath.Join(t.TempDir(), "users.txt")
	write := func(s string) {
		if err := os.WriteFile(file, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`"app" "all tenants"` + "\n" +
		`"report" "only acme"` + "\n" + `;walpin: "report" tenants=acme` + "\n" +
		`"both" "two"` + "\n" + `;walpin: "both" tenants=acme,globex` + "\n")
	p := start(t, "proxy", "-store", e.path, "-blue", blueDSN, "-green", greenDSN, "-tenants", "acme,globex",
		"-listen", addr, "-auth-file", file, "-metrics-listen", metrics)
	p.waitLog(t, e.ctx, "proxy listening")
	try := func(user, password, tenant string) error {
		t.Helper()
		c, err := pgx.Connect(e.ctx, dsn(user, password, addr, tenant, "disable", ""))
		if err != nil {
			return err
		}
		defer c.Close(e.ctx)
		var one int
		return c.QueryRow(e.ctx, "SELECT 1").Scan(&one)
	}
	for _, c := range []struct{ user, password, tenant string }{
		{"app", "all tenants", "acme"}, {"app", "all tenants", "globex"},
		{"report", "only acme", "acme"}, {"both", "two", "acme"}, {"both", "two", "globex"},
	} {
		if err := try(c.user, c.password, c.tenant); err != nil {
			t.Errorf("%s on %s: %v", c.user, c.tenant, err)
		}
	}
	err := try("report", "only acme", "globex")
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "28000" || !strings.Contains(pgErr.Message, `"report"`) || !strings.Contains(pgErr.Message, `"globex"`) {
		t.Fatalf("want a refusal naming the user and the tenant, got %v", err)
	}
	t.Logf("refused: %s", pgErr.Message)
	// Without the password nothing is learnt about what the user may use.
	err = try("report", "wrong", "globex")
	if err == nil || strings.Contains(err.Error(), "may not connect") {
		t.Fatalf("a wrong password was told about tenants: %v", err)
	}

	body := func() string {
		resp, err := http.Get("http://" + metrics + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	if m := body(); !strings.Contains(m, "walpin_proxy_denied_logins_total 1\n") {
		t.Fatalf("the refusal is not counted:\n%s", m)
	}

	// A reload changes what new logins may use, and a mistake changes nothing.
	hup := func(want string) {
		t.Helper()
		if err := p.cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		p.waitLog(t, e.ctx, want)
	}
	write(`"report" "only acme"` + "\n" + `;walpin: "report" tenants=acme,globex` + "\n")
	hup("users reloaded: 1")
	if err := try("report", "only acme", "globex"); err != nil {
		t.Fatalf("after the reload: %v", err)
	}
	write(`"report" "only acme"` + "\n" + `;walpin: "report" tenants=nowhere` + "\n")
	hup("not in -tenants")
	write(`"report" "only acme"` + "\n" + `;walpin: "nobody" tenants=acme` + "\n")
	hup("not in the file")
	if err := try("report", "only acme", "globex"); err != nil {
		t.Fatalf("a bad file changed what is allowed: %v", err)
	}
}

// MaxClientConns refuses the connection over the cap with SQLSTATE 53300, and
// lets one in again once another has gone.
func TestMaxClientConns(t *testing.T) {
	e := setup(t)
	addr := e.startProxy(t, func(o *proxy.Options) { o.MaxClientConns = 2 })
	dsn := "postgres://postgres@" + addr + "/acme?sslmode=disable"
	connect := func() (*pgx.Conn, error) { return pgx.Connect(e.ctx, dsn) }
	a, err := connect()
	if err != nil {
		t.Fatal(err)
	}
	b, err := connect()
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(e.ctx)
	var pe *pgconn.PgError
	if c, err := connect(); !errors.As(err, &pe) || pe.Code != "53300" {
		if c != nil {
			c.Close(e.ctx)
		}
		t.Fatalf("third connection: want 53300, got %v", err)
	}
	a.Close(e.ctx)
	for {
		c, err := connect()
		if err == nil {
			c.Close(e.ctx)
			return
		}
		if e.ctx.Err() != nil {
			t.Fatalf("no room after a connection closed: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
