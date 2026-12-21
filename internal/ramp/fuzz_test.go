package ramp

import (
	"strings"
	"testing"

	"github.com/apjapj/walpin/internal/pin"
)

// A ramp file moves tenants, so Parse must take nothing it does not
// understand: what it accepts is a percentage from 0 to 100 and overrides that
// name a cluster.
func FuzzParse(f *testing.F) {
	for _, s := range []string{"", "0", "100%", "50\nacme = green\n", "# c\n\n 7 %\nacme=blue", "101", "-1", "5\n5", "a = red", "a b = blue", "= blue", "1e2", "0x10", "+5", "5\x00"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		c, err := Parse(s)
		if err != nil {
			return
		}
		if c.Percent < 0 || c.Percent > 100 {
			t.Fatalf("%q: accepted %d%%", s, c.Percent)
		}
		for name, cl := range c.Overrides {
			if cl != pin.Blue && cl != pin.Green {
				t.Fatalf("%q: %s goes to %q", s, name, cl)
			}
			if name == "" || strings.ContainsAny(name, " \t,\n=") {
				t.Fatalf("%q: tenant name %q", s, name)
			}
		}
	})
}
