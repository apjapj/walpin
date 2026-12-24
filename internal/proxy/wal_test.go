package proxy

import "testing"

func TestServerMajor(t *testing.T) {
	for v, want := range map[string]int{
		"18.1": 18, "16.9 (Debian 16.9-1.pgdg120+1)": 16, "19beta1": 19, "17devel": 17, "": 0, "x": 0,
	} {
		if got := serverMajor(v); got != want {
			t.Errorf("serverMajor(%q) = %d, want %d", v, got, want)
		}
	}
}
