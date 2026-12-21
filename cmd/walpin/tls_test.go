package main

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
	"os"
	"path/filepath"
	"testing"
	"time"
)

// issue makes a certificate signed by parent (itself if nil) and returns it
// with the paths of its PEM certificate and key.
func issue(t *testing.T, name string, parent *tls.Certificate) (tls.Certificate, string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, IsCA: parent == nil, BasicConstraintsValid: true,
	}
	signer, signKey := tmpl, any(key)
	if parent != nil {
		if signer, err = x509.ParseCertificate(parent.Certificate[0]); err != nil {
			t.Fatal(err)
		}
		signKey = parent.PrivateKey
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, signer, &key.PublicKey, signKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, certPath, keyPath
}

func TestTLSConfig(t *testing.T) {
	_, serverCert, serverKey := issue(t, "server", nil)
	ca, caPath, _ := issue(t, "client CA", nil)
	good, _, _ := issue(t, "app", &ca)
	other, _, _ := issue(t, "someone else", nil)

	if c, err := tlsConfig("", "", ""); c != nil || err != nil {
		t.Fatalf("no TLS: %v %v", c, err)
	}
	if _, err := tlsConfig("", "", caPath); err == nil {
		t.Fatal("a client CA without a server certificate was accepted")
	}
	if _, err := tlsConfig(serverCert, serverKey, serverKey); err == nil {
		t.Fatal("a client CA file with no certificate in it was accepted")
	}
	if _, err := tlsConfig(serverCert, serverKey, filepath.Join(t.TempDir(), "none")); err == nil {
		t.Fatal("a missing client CA file was accepted")
	}
	plain, err := tlsConfig(serverCert, serverKey, "")
	if err != nil || plain.ClientAuth != tls.NoClientCert {
		t.Fatalf("server TLS only: %v", err)
	}
	conf, err := tlsConfig(serverCert, serverKey, caPath)
	if err != nil {
		t.Fatal(err)
	}

	// handshake runs one TLS handshake against conf and exchanges a byte, so
	// that the server's verdict on the client's certificate has arrived.
	handshake := func(certs ...tls.Certificate) error {
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		srv := tls.Server(a, conf)
		done := make(chan error, 1)
		go func() {
			err := srv.Handshake()
			if err == nil {
				_, err = srv.Write([]byte{1})
			}
			done <- err
		}()
		cl := tls.Client(b, &tls.Config{InsecureSkipVerify: true, Certificates: certs}) // the server's certificate is not what is tested
		cl.SetDeadline(time.Now().Add(5 * time.Second))
		if err := cl.Handshake(); err != nil {
			return err
		}
		if _, err := cl.Read(make([]byte, 1)); err != nil {
			return err
		}
		return <-done
	}
	if err := handshake(good); err != nil {
		t.Fatalf("a certificate signed by the client CA: %v", err)
	}
	if err := handshake(); err == nil {
		t.Fatal("a client without a certificate got in")
	}
	if err := handshake(other); err == nil {
		t.Fatal("a certificate from another authority got in")
	}
}
