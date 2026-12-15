package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlanCmdExitCodes(t *testing.T) {
	dir := t.TempDir()
	rampFile := filepath.Join(dir, "ramp")
	os.WriteFile(rampFile, []byte("0\nvip = blue\n"), 0o600)
	badRamp := filepath.Join(dir, "bad")
	os.WriteFile(badRamp, []byte("lots\n"), 0o600)
	tests := []struct {
		name string
		args []string
		want int
	}{
		{"fine", []string{"-tenants", "a,b,c", "-steps", "50,100"}, 0},
		{"with a ramp file", []string{"-tenants", "a,vip", "-steps", "100", "-ramp-file", rampFile}, 0},
		{"json", []string{"-tenants", "a,b", "-steps", "100", "-json"}, 0},
		{"no tenants", []string{"-steps", "100"}, 2},
		{"steps that do not rise", []string{"-tenants", "a", "-steps", "50,25"}, 2},
		{"steps not numbers", []string{"-tenants", "a", "-steps", "half"}, 2},
		{"bad ramp file", []string{"-tenants", "a", "-ramp-file", badRamp}, 2},
		{"one connection string only", []string{"-tenants", "a", "-blue", "x"}, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("WALPIN_TENANTS", "")
			t.Setenv("WALPIN_TENANTS_FILE", "")
			t.Setenv("WALPIN_BLUE", "")
			t.Setenv("WALPIN_GREEN", "")
			if got := planCmd(tt.args); got != tt.want {
				t.Fatalf("exit %d, want %d", got, tt.want)
			}
		})
	}
}

func TestJoin(t *testing.T) {
	n := []string{"a", "b", "c", "d"}
	for _, tt := range []struct {
		n    int
		want string
	}{{0, ""}, {2, "a, b and 2 more"}, {4, "a, b, c, d"}, {-1, "a, b, c, d"}, {9, "a, b, c, d"}} {
		if got := join(n, tt.n); got != tt.want {
			t.Errorf("join(%d) = %q, want %q", tt.n, got, tt.want)
		}
	}
	if strings.Contains(join(nil, 3), "more") {
		t.Error("empty list printed a count")
	}
}
