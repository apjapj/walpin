package proxy

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/DataDog/pg-proxy/pkg/scram"
)

// User is a client login of the proxy. It is independent of the PostgreSQL
// roles on the clusters, which the proxy connects as.
type User struct {
	Name     string
	verifier *scram.Verifier
}

// ParseAuthFile reads users in PgBouncer's auth_file format, so the same file
// can serve both:
//
//	"user" "plain-text password"
//	"user" "SCRAM-SHA-256$4096:salt$storedkey:serverkey"
//
// Fields are in double quotes, a quote inside a field is written twice, lines
// starting with ';' are comments, and anything after the second field is
// ignored. MD5 hashes are refused: they cannot be used with SCRAM. Errors name
// the line, never its contents.
func ParseAuthFile(r io.Reader) ([]User, error) {
	var users []User
	seen := map[string]bool{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 64*1024)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, ";") {
			continue
		}
		fields, err := quotedFields(line, 2)
		if err != nil {
			return nil, fmt.Errorf("auth file line %d: %w", n, err)
		}
		name, secret := fields[0], fields[1]
		if name == "" || seen[name] {
			return nil, fmt.Errorf("auth file line %d: user name is empty or repeated", n)
		}
		seen[name] = true
		var v *scram.Verifier
		switch {
		case strings.HasPrefix(secret, "SCRAM-SHA-256$"):
			v, err = scram.ParseVerifier(secret)
		case strings.HasPrefix(secret, "md5") && len(secret) == 35:
			return nil, fmt.Errorf("auth file line %d: MD5 password hashes are not supported; use a plain-text password or a SCRAM-SHA-256 secret", n)
		case secret == "":
			return nil, fmt.Errorf("auth file line %d: empty password", n)
		default:
			v, err = scram.NewVerifier(secret)
		}
		if err != nil {
			return nil, fmt.Errorf("auth file line %d: %w", n, err)
		}
		users = append(users, User{Name: name, verifier: v})
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("auth file: %w", err)
	}
	if len(users) == 0 {
		return nil, errors.New("auth file has no users")
	}
	return users, nil
}

// quotedFields reads the first n double-quoted fields of a line.
func quotedFields(line string, n int) ([]string, error) {
	var out []string
	i := 0
	for len(out) < n {
		for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		if i >= len(line) || line[i] != '"' {
			return nil, fmt.Errorf("expected %d double-quoted fields", n)
		}
		i++
		var b strings.Builder
		for {
			if i >= len(line) {
				return nil, errors.New("unterminated quote")
			}
			if line[i] == '"' {
				if i+1 < len(line) && line[i+1] == '"' {
					b.WriteByte('"')
					i += 2
					continue
				}
				i++
				break
			}
			b.WriteByte(line[i])
			i++
		}
		out = append(out, b.String())
	}
	return out, nil
}
