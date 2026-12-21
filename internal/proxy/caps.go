package proxy

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// tenantCaps bounds how many transactions each tenant has open at once, so
// that one tenant cannot hold every connection to a cluster while the others
// wait. A tenant's entry exists only while it has transactions open or
// waiting.
type tenantCaps struct {
	max  int
	wait time.Duration
	mu   sync.Mutex
	m    map[string]*tenantCap
	// waits counts transactions that had to wait, timeouts those that gave up.
	waits, timeouts atomic.Uint64
}

type tenantCap struct {
	slots chan struct{}
	users int // open or waiting; the entry goes when it reaches zero
}

// take waits for a place for tenant and returns the function that gives it
// back, which must be called once. Without a limit it returns at once.
func (c *tenantCaps) take(ctx context.Context, tenant string) (free func(), err error) {
	if c.max <= 0 {
		return func() {}, nil
	}
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]*tenantCap{}
	}
	t := c.m[tenant]
	if t == nil {
		t = &tenantCap{slots: make(chan struct{}, c.max)}
		c.m[tenant] = t
	}
	t.users++
	c.mu.Unlock()
	leave := func() {
		c.mu.Lock()
		if t.users--; t.users == 0 {
			delete(c.m, tenant)
		}
		c.mu.Unlock()
	}
	free = func() {
		<-t.slots
		leave()
	}
	select {
	case t.slots <- struct{}{}:
		return free, nil
	default:
	}
	c.waits.Add(1)
	timer := time.NewTimer(c.wait)
	defer timer.Stop()
	select {
	case t.slots <- struct{}{}:
		return free, nil
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	case <-timer.C:
		leave()
		c.timeouts.Add(1)
		return nil, fmt.Errorf("the tenant has had %d transactions open for %v (-tenant-max-conns, -tenant-max-wait)", c.max, c.wait)
	}
}
