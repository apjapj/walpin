//go:build proxy

package proxy_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/proxy"
)

// With ReportSessionState the proxy says what a client left on its connection,
// once for each kind, and says nothing about state that ends with the
// transaction.
func TestReportSessionState(t *testing.T) {
	e := setup(t)
	var mu sync.Mutex
	var lines []string
	e.addr = e.startProxy(t, func(o *proxy.Options) {
		o.ReportSessionState = true
		o.Logf = func(f string, a ...any) {
			mu.Lock()
			lines = append(lines, fmt.Sprintf(f, a...))
			mu.Unlock()
		}
	})
	c := e.client(t, pgx.QueryExecModeSimpleProtocol)
	do := func(q string) {
		t.Helper()
		if _, err := c.Exec(e.ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	reported := func(kind string) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, l := range lines {
			if strings.Contains(l, "left "+kind+" on its connection") {
				return true
			}
		}
		return false
	}
	// State that ends with its transaction is not session state.
	do("BEGIN; CREATE TEMP TABLE gone (v int) ON COMMIT DROP; SELECT pg_advisory_xact_lock(7); DECLARE c CURSOR FOR SELECT 1; SET LOCAL work_mem = '9MB'; COMMIT")
	do("SELECT 1")
	do("SET work_mem = '7MB'")         // a setting is the proxy's own business, reported elsewhere
	time.Sleep(300 * time.Millisecond) // the report follows the transaction
	mu.Lock()
	for _, l := range lines {
		if strings.Contains(l, "on its connection") {
			t.Fatalf("reported state that ended with its transaction: %s", l)
		}
	}
	mu.Unlock()

	for kind, q := range map[string]string{
		"temporary tables":       "CREATE TEMP TABLE scratch (v int)",
		"session advisory locks": "SELECT pg_advisory_lock(42)",
		"LISTEN":                 "LISTEN news",
		"SQL PREPARE":            "PREPARE q AS SELECT 1",
		"WITH HOLD cursors":      "BEGIN; DECLARE held CURSOR WITH HOLD FOR SELECT 1; COMMIT",
	} {
		do(q)
		for !reported(kind) {
			if e.ctx.Err() != nil {
				t.Fatalf("%s: not reported after %q; log: %v", kind, q, lines)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	// Once for each tenant and kind.
	do("CREATE TEMP TABLE scratch (v int)")
	do("SELECT 1")
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	n := 0
	for _, l := range lines {
		if strings.Contains(l, "left temporary tables") {
			n++
		}
	}
	mu.Unlock()
	if n != 1 {
		t.Fatalf("temporary tables logged %d times", n)
	}
}

// A proxy that asks for client certificates lets in only a client that has one
// from the right authority, and that client still needs its password.
func TestClientCertificate(t *testing.T) {
	e := setup(t)
	users, err := proxy.ParseAuthFile(strings.NewReader("\"app\" \"correct horse\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	server, ca := selfSigned(t)
	// An authority of its own for clients. (selfSigned's certificate is for
	// servers only, and Go then refuses client certificates signed by it.)
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "walpin test client CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, IsCA: true, BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "some service"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	good := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	other, _ := selfSigned(t)

	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	addr := e.startProxy(t, func(o *proxy.Options) {
		o.Users = users
		o.TLS = &tls.Config{Certificates: []tls.Certificate{server}, MinVersion: tls.VersionTLS12, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert}
	})
	try := func(password string, certs ...tls.Certificate) error {
		cfg, err := pgx.ParseConfig(dsn("app", password, addr, "acme", "verify-full", ca))
		if err != nil {
			return err
		}
		cfg.TLSConfig.Certificates = certs
		c, err := pgx.ConnectConfig(e.ctx, cfg)
		if err != nil {
			return err
		}
		defer c.Close(e.ctx)
		var one int
		return c.QueryRow(e.ctx, "SELECT 1").Scan(&one)
	}
	if err := try("correct horse", good); err != nil {
		t.Fatalf("certificate from the client CA and the right password: %v", err)
	}
	if err := try("correct horse"); err == nil {
		t.Fatal("a client without a certificate got in")
	}
	if err := try("correct horse", other); err == nil {
		t.Fatal("a certificate from another authority got in")
	}
	if err := try("wrong", good); err == nil {
		t.Fatal("a good certificate got in with the wrong password")
	}
}
