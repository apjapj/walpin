package main

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"unicode"
)

// readTenants reads a -tenants-file: names one per line, or several separated
// by commas. Blank lines and lines starting with # are skipped. A file has no
// size limit, unlike an argument or an environment variable (128 KiB on Linux).
func readTenants(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("tenants file: %w", err)
	}
	defer f.Close()
	var names []string
	seen := map[string]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "#") {
			continue
		}
		for _, name := range strings.Split(line, ",") {
			if name = strings.TrimSpace(name); name == "" {
				continue
			}
			if strings.ContainsAny(name, " \t#") {
				return nil, fmt.Errorf("tenants file line %d: a name holds a space or #; comments need their own line", n)
			}
			if strings.IndexFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) >= 0 {
				return nil, fmt.Errorf("tenants file line %d: a name holds a control character or a space", n)
			}
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("tenants file: %w", err)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("tenants file %s has no names", path)
	}
	return names, nil
}
