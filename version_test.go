package walpin

import (
	"os"
	"strings"
	"testing"
)

func TestVersionIsDocumented(t *testing.T) {
	for _, name := range []string{"CHANGELOG.md", "README.md"} {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), Version) {
			t.Errorf("%s does not mention version %s", name, Version)
		}
	}
}
