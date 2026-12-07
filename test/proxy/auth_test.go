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
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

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
