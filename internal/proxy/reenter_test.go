package proxy

import (
	"testing"

	"github.com/apjapj/walpin/internal/pin"
)

func TestReenterCall(t *testing.T) {
	for _, c := range []struct {
		e            pin.Epoch
		enter, again string
	}{
		{pin.Epoch{}, "walpin.enter('h1')", "walpin.reenter('h1')"},
		{pin.Epoch{System: "s", Timeline: 3}, "walpin.enter('h1', 's', 3)", "walpin.reenter('h1', 's', 3)"},
	} {
		if got := enterCall("h1", c.e); got != c.enter {
			t.Errorf("enterCall = %s, want %s", got, c.enter)
		}
		if got := reenterCall("h1", c.e); got != c.again {
			t.Errorf("reenterCall = %s, want %s", got, c.again)
		}
	}
}
