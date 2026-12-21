// Package ramp holds where unpinned tenants go: a share of them to green, and
// named tenants fixed to one cluster. It can change while the proxy runs. It is
// read from a file, so an operator changes the ramp by editing the file and
// signalling the proxy.
package ramp

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/router"
)

// Config is one reading of the ramp.
type Config struct {
	// Percent is the share of tenants sent to green, 0 to 100.
	Percent int
	// Overrides fix named tenants to a cluster, whatever the percentage says.
	Overrides map[string]pin.Cluster
}

// Preferred is where a tenant with no pin goes.
func (c *Config) Preferred(migrationID, tenant string) pin.Cluster {
	if cl, ok := c.Overrides[tenant]; ok {
		return cl
	}
	return router.Preferred(migrationID, tenant, c.Percent)
}

// Ramp is a Config that can be replaced while others read it.
type Ramp struct{ v atomic.Pointer[Config] }

// New returns a Ramp at percent, which must be 0 to 100, with no overrides.
func New(percent int) (*Ramp, error) {
	r := &Ramp{}
	if err := r.Set(percent); err != nil {
		return nil, err
	}
	return r, nil
}

// Get returns the current reading. Do not change it.
func (r *Ramp) Get() *Config { return r.v.Load() }

// Percent returns the current percentage.
func (r *Ramp) Percent() int { return r.Get().Percent }

// Preferred is where a tenant with no pin goes now.
func (r *Ramp) Preferred(migrationID, tenant string) pin.Cluster {
	return r.Get().Preferred(migrationID, tenant)
}

// Set changes the percentage and clears the overrides. Out of range values are
// refused and change nothing.
func (r *Ramp) Set(percent int) error {
	if percent < 0 || percent > 100 {
		return fmt.Errorf("ramp %d%% is outside 0 to 100", percent)
	}
	r.v.Store(&Config{Percent: percent})
	return nil
}

// Apply replaces the ramp with c, which came from Parse.
func (r *Ramp) Apply(c Config) { r.v.Store(&c) }

// Parse reads a ramp file. It holds one line with a whole number from 0 to 100,
// with an optional percent sign, and any number of lines "tenant = blue" or
// "tenant = green". Blank lines and lines starting with # are ignored. Anything
// else is an error, so that a half-written or mistyped file never moves the
// ramp.
func Parse(text string) (Config, error) {
	c := Config{Overrides: map[string]pin.Cluster{}}
	seen := false
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if name, val, ok := strings.Cut(line, "="); ok {
			name, val = strings.TrimSpace(name), strings.TrimSpace(val)
			if name == "" || strings.ContainsAny(name, " \t,") {
				return Config{}, fmt.Errorf("line %d: %q is not a tenant name", i+1, name)
			}
			cl := pin.Cluster(val)
			if cl != pin.Blue && cl != pin.Green {
				return Config{}, fmt.Errorf("line %d: %s must go to blue or green, not %q", i+1, name, val)
			}
			if _, dup := c.Overrides[name]; dup {
				return Config{}, fmt.Errorf("line %d: %s appears twice", i+1, name)
			}
			c.Overrides[name] = cl
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(strings.TrimSuffix(line, "%")))
		if err != nil {
			return Config{}, fmt.Errorf("line %d: expected a whole number from 0 to 100 or \"tenant = blue|green\", got %q", i+1, line)
		}
		if n < 0 || n > 100 {
			return Config{}, fmt.Errorf("line %d: ramp %d%% is outside 0 to 100", i+1, n)
		}
		if seen {
			return Config{}, fmt.Errorf("line %d: the percentage is given twice", i+1)
		}
		c.Percent, seen = n, true
	}
	if !seen {
		return Config{}, fmt.Errorf("the file has no percentage: a line with a whole number from 0 to 100")
	}
	return c, nil
}

// Reload reads path and replaces the ramp. On any error the ramp keeps its value.
func (r *Ramp) Reload(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return *r.Get(), err
	}
	c, err := Parse(string(b))
	if err != nil {
		return *r.Get(), fmt.Errorf("%s: %w", path, err)
	}
	r.v.Store(&c)
	return c, nil
}

// Describe says what a Config does, in one line, for logs.
func (c Config) Describe() string {
	s := fmt.Sprintf("%d%% of unpinned tenants to green", c.Percent)
	if len(c.Overrides) > 0 {
		var names []string
		for n, cl := range c.Overrides {
			names = append(names, n+"="+string(cl))
		}
		sort.Strings(names)
		s += ", fixed: " + strings.Join(names, " ")
	}
	return s
}
