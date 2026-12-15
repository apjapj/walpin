package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Usage output must not repeat connection strings from the environment: they can
// hold passwords, and help ends up in terminals, logs and bug reports.
func TestHelpDoesNotPrintConnectionStrings(t *testing.T) {
	if args := os.Getenv("WALPIN_HELP_ARGS"); args != "" {
		os.Args = append([]string{"walpin"}, strings.Fields(args)...)
		main()
		return
	}
	const marker = "marker-from-the-environment"
	for _, cmd := range []string{"init", "proxy", "run", "status", "check", "drift", "plan"} {
		for _, arg := range []string{"-h", "-no-such-flag"} {
			c := exec.Command(os.Args[0], "-test.run=^TestHelpDoesNotPrintConnectionStrings$")
			c.Env = append(os.Environ(), "WALPIN_HELP_ARGS="+cmd+" "+arg,
				"WALPIN_BLUE=host="+marker, "WALPIN_GREEN=host="+marker, "WALPIN_STORE_DSN=host="+marker)
			out, _ := c.CombinedOutput()
			if !strings.Contains(string(out), "-blue") && !strings.Contains(string(out), "-store") {
				t.Errorf("%s %s: no usage printed:\n%s", cmd, arg, out)
			}
			if strings.Contains(string(out), marker) {
				t.Errorf("%s %s prints a connection string from the environment:\n%s", cmd, arg, out)
			}
		}
	}
}
