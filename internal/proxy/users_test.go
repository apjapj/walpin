package proxy

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/DataDog/pg-proxy/pkg/listener"
	"github.com/DataDog/pg-proxy/pkg/protocol"
	"github.com/DataDog/pg-proxy/pkg/server"
	"github.com/jackc/pgx/v5/pgproto3"
)

const scramVerifier = "SCRAM-SHA-256$4096:c2FsdHNhbHRzYWx0c2FsdA==$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=" // pragma: allowlist-secret gitleaks:allow (a made-up verifier)

func TestParseAuthFile(t *testing.T) {
	in := "; comment\n\n\"app\" \"pass \"\"word\"\n  \"scram\"   \"" + scramVerifier + "\" \"ignored\"\n"
	users, err := ParseAuthFile(strings.NewReader(in))
	if err != nil || len(users) != 2 || users[0].Name != "app" || users[1].Name != "scram" {
		t.Fatalf("%v %v", users, err)
	}
}

func TestParseAuthFileRefusals(t *testing.T) {
	for name, in := range map[string]string{
		"md5":        "\"u\" \"md545f2603610af569b6155c45067268c6b\"\n",
		"one field":  "\"u\"\n",
		"unquoted":   "u p\n",
		"unclosed":   "\"u\" \"p\n",
		"repeated":   "\"u\" \"a\"\n\"u\" \"b\"\n",
		"empty name": "\"\" \"a\"\n",
		"empty pass": "\"u\" \"\"\n",
		"bad scram":  "\"u\" \"SCRAM-SHA-256$x\"\n",
		"no users":   "; nothing\n",
	} {
		if _, err := ParseAuthFile(strings.NewReader(in)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestErrorsNeverShowSecrets(t *testing.T) {
	_, err := ParseAuthFile(strings.NewReader("\"u\" \"SCRAM-SHA-256$hunter2\"\n"))
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("%v", err)
	}
}

func TestCheckListen(t *testing.T) {
	for _, c := range []struct {
		listen        string
		auth, tls, ok bool
	}{
		{"127.0.0.1:6432", false, false, true},
		{"[::1]:6432", false, false, true},
		{"0.0.0.0:6432", false, false, false},
		{"0.0.0.0:6432", true, false, false},
		{"0.0.0.0:6432", false, true, false},
		{"0.0.0.0:6432", true, true, true},
		{"192.0.2.3:6432", true, true, true},
		{"localhost:6432", false, false, false},
	} {
		if err := checkListen(c.listen, c.auth, c.tls); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

func TestParseAuthFileTenants(t *testing.T) {
	in := "\"app\" \"a\"\n\"report\" \"b\"\n;walpin: \"report\" tenants=acme, globex\n; walpin: not a directive\n\"x\"\"y\" \"c\"\n"
	users, err := ParseAuthFile(strings.NewReader(in))
	if err != nil || len(users) != 3 {
		t.Fatalf("%v %v", users, err)
	}
	if users[0].Tenants != nil || len(users[1].Tenants) != 2 || users[1].Tenants[1] != "globex" || users[2].Tenants != nil {
		t.Fatalf("%+v", users)
	}
	// A directive may come before its user.
	users, err = ParseAuthFile(strings.NewReader(";walpin: \"u\" tenants=a\n\"u\" \"p\"\n"))
	if err != nil || len(users[0].Tenants) != 1 {
		t.Fatalf("%v %v", users, err)
	}
}

func TestParseAuthFileTenantRefusals(t *testing.T) {
	for name, in := range map[string]string{
		"no user":     "\"u\" \"p\"\n;walpin: \"v\" tenants=a\n",
		"twice":       "\"u\" \"p\"\n;walpin: \"u\" tenants=a\n;walpin: \"u\" tenants=b\n",
		"empty list":  "\"u\" \"p\"\n;walpin: \"u\" tenants=\n",
		"empty name":  "\"u\" \"p\"\n;walpin: \"u\" tenants=a,,b\n",
		"unquoted":    "\"u\" \"p\"\n;walpin: u tenants=a\n",
		"unknown key": "\"u\" \"p\"\n;walpin: \"u\" databases=a\n",
		"no key":      "\"u\" \"p\"\n;walpin: \"u\"\n",
		"blank user":  "\"u\" \"p\"\n;walpin: \"\" tenants=a\n",
	} {
		if _, err := ParseAuthFile(strings.NewReader(in)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoginsRefuseUnknownTenant(t *testing.T) {
	users, err := ParseAuthFile(strings.NewReader("\"u\" \"p\"\n;walpin: \"u\" tenants=a,zzz\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newLogins(users, []string{"a", "b"}, nil); err == nil || !strings.Contains(err.Error(), "zzz") {
		t.Fatalf("%v", err)
	}
	if _, err := newLogins(users, []string{"a", "zzz"}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestLocalUserReportsRefusal(t *testing.T) {
	var asked []string
	login := localUser("walpin_proxy", func(u string) { asked = append(asked, u) })
	sent := &sentMessages{}
	if _, err := login(context.Background(), listener.StartupRequest{User: "app"}, listener.StartupResult[server.ResolvedStartup]{}, sent); err == nil {
		t.Fatal("another user must be refused")
	}
	if res, err := login(context.Background(), listener.StartupRequest{User: "walpin_proxy"}, listener.StartupResult[server.ResolvedStartup]{}, nil); err != nil || res.Service != "walpin_proxy" {
		t.Fatalf("%+v %v", res, err)
	}
	if len(asked) != 1 || asked[0] != "app" {
		t.Fatalf("reported %v, want only app", asked)
	}
	// The client is told why, without the name of the user that would get in.
	if len(sent.errs) != 1 || sent.errs[0].Code != "28000" || !strings.Contains(sent.errs[0].Message, `"app"`) ||
		strings.Contains(sent.errs[0].Message+sent.errs[0].Hint, "walpin_proxy\"") {
		t.Fatalf("told the client %+v", sent.errs)
	}
}

// sentMessages records the errors a login sent to its client.
type sentMessages struct{ errs []*pgproto3.ErrorResponse }

func (s *sentMessages) Send(m pgproto3.BackendMessage) error {
	if e, ok := m.(*pgproto3.ErrorResponse); ok {
		s.errs = append(s.errs, e)
	}
	return nil
}
func (s *sentMessages) Receive() (pgproto3.FrontendMessage, error) { return nil, io.EOF }

func TestGateRefusesWhileDraining(t *testing.T) {
	p := &Proxy{}
	calls := 0
	login := p.gate(func(context.Context, listener.StartupRequest, listener.StartupResult[server.ResolvedStartup], protocol.Exchange) (listener.AuthenticationResult, error) {
		calls++
		return listener.AuthenticationResult{Service: "app"}, nil
	})
	sent := &sentMessages{}
	if _, err := login(context.Background(), listener.StartupRequest{User: "app"}, listener.StartupResult[server.ResolvedStartup]{}, sent); err != nil || calls != 1 {
		t.Fatalf("not draining: %v, %d calls", err, calls)
	}
	p.Drain()
	if _, err := login(context.Background(), listener.StartupRequest{User: "app"}, listener.StartupResult[server.ResolvedStartup]{}, sent); !errors.Is(err, listener.ErrAuthenticationFailed) || calls != 1 {
		t.Fatalf("draining: %v, %d calls: the login check must not run", err, calls)
	}
	if len(sent.errs) != 1 || sent.errs[0].Code != "57P03" || p.drainRefused.Load() != 1 {
		t.Fatalf("told the client %+v, counted %d", sent.errs, p.drainRefused.Load())
	}
}
