package main

import (
	"path/filepath"
	"testing"
)

// An unusable -max-conns is refused before the proxy connects anywhere.
func TestProxyRefusesBadMaxConns(t *testing.T) {
	store := filepath.Join(t.TempDir(), "pins.db")
	for _, v := range []string{"0", "-1", "10001"} {
		code := proxyCmd([]string{"-store", store, "-blue", "host=b", "-green", "host=g", "-tenants", "t1", "-max-conns", v})
		if code != 2 {
			t.Errorf("-max-conns %s: exit %d, want 2", v, code)
		}
	}
}
