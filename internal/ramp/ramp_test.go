package ramp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apjapj/walpin/internal/pin"
)

func TestParse(t *testing.T) {
	for in, want := range map[string]int{"0": 0, "25\n": 25, " 100 ": 100, "40%\n": 40, "# first\n\n 7\n": 7} {
		if got, err := Parse(in); err != nil || got.Percent != want || len(got.Overrides) != 0 {
			t.Errorf("Parse(%q) = %+v, %v; want %d", in, got, err, want)
		}
	}
	c, err := Parse("25\nacme = green\n# keep these\nglobex=blue\n")
	if err != nil || c.Percent != 25 || c.Overrides["acme"] != pin.Green || c.Overrides["globex"] != pin.Blue || len(c.Overrides) != 2 {
		t.Fatalf("overrides: %+v, %v", c, err)
	}
	for _, in := range []string{"", "\n", "# only a comment", "-1", "101", "abc", "2.5", "10 20", "50%%", "5 0", "10\n20",
		"acme=green", "10\nacme=red", "10\nacme=", "10\n=blue", "10\nacme=blue\nacme=green", "10\nac me=blue", "10\na,b=blue"} {
		if _, err := Parse(in); err == nil {
			t.Errorf("Parse(%q) succeeded", in)
		}
	}
}

func TestOverridesWinOverThePercentage(t *testing.T) {
	c, err := Parse("100\nstays = blue\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Preferred("m", "stays"); got != pin.Blue {
		t.Errorf("an override to blue at 100%% went to %s", got)
	}
	if got := c.Preferred("m", "anyone"); got != pin.Green {
		t.Errorf("at 100%% an ordinary tenant went to %s", got)
	}
	c, _ = Parse("0\ncanary = green\n")
	if c.Preferred("m", "canary") != pin.Green || c.Preferred("m", "other") != pin.Blue {
		t.Errorf("a canary at 0%% did not work")
	}
}

func TestReloadKeepsValueOnError(t *testing.T) {
	r, err := New(10)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ramp")
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("60\nacme=green\n")
	if c, err := r.Reload(path); err != nil || c.Percent != 60 || r.Percent() != 60 || r.Preferred("m", "acme") != pin.Green {
		t.Fatalf("reload: %+v %v, now %d", c, err, r.Percent())
	}
	for _, bad := range []string{"", "lots", "101", "50\nacme=red"} {
		write(bad)
		if _, err := r.Reload(path); err == nil {
			t.Fatalf("reload of %q succeeded", bad)
		}
		if r.Percent() != 60 || r.Get().Overrides["acme"] != pin.Green {
			t.Fatalf("a bad file moved the ramp to %+v", r.Get())
		}
	}
	os.Remove(path)
	if _, err := r.Reload(path); err == nil || r.Percent() != 60 {
		t.Fatalf("a missing file must keep the ramp: %v, %d", err, r.Percent())
	}
	write("5\n")
	if _, err := r.Reload(path); err != nil || len(r.Get().Overrides) != 0 {
		t.Fatalf("dropping an override line must drop the override: %v %+v", err, r.Get())
	}
	if _, err := New(101); err == nil {
		t.Fatal("New(101) succeeded")
	}
	if d := (Config{Percent: 5, Overrides: map[string]pin.Cluster{"b": pin.Blue, "a": pin.Green}}).Describe(); !strings.Contains(d, "a=green b=blue") {
		t.Fatalf("describe: %q", d)
	}
}
