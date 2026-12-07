package proxy

import (
	"strings"
	"testing"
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
