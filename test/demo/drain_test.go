//go:build demo

package demo

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/pin/sqlite"
	"github.com/apjapj/walpin/internal/release"
)

// A tenant with continuous traffic is moved from blue to green. Every
// transaction counts the tenant's rows before inserting one, and must see every
// write that completed before it began, on whichever cluster it runs.
func TestBusyTenantDrain(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		s := pin.NewMemory(0, nil)
		busyTenantDrain(t, "mem", s, s)
	})
	// Two handles on one file stand in for two proxies: one serves writes, the
	// other releases and drains.
	t.Run("sqlite", func(t *testing.T) {
		ctx := context.Background()
		path := filepath.Join(t.TempDir(), "pins.db")
		if err := sqlite.Init(ctx, path); err != nil {
			t.Fatal(err)
		}
		var handles [2]*sqlite.Store
		for i := range handles {
			s, err := sqlite.Open(ctx, path, 0, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.Close() })
			handles[i] = s
		}
		busyTenantDrain(t, "lite", handles[0], handles[1])
	})
}

func busyTenantDrain(t *testing.T, tenant string, store, operator pin.Store) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var target atomic.Value
	target.Store(pin.Blue)
	var completed, onGreen atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup

	write := func(key string) error {
		owner, tx, err := store.Begin(ctx, tenant, target.Load().(pin.Cluster))
		if err != nil {
			return err
		}
		want := completed.Load()
		out, err := query(ctx, owner, "SELECT count(*) FROM customers WHERE tenant LIKE '"+tenant+"-%'; "+
			"INSERT INTO customers VALUES ('"+key+"', 'x')")
		if err != nil {
			return err
		}
		seen, err := strconv.ParseInt(out, 10, 64)
		if err != nil {
			return err
		}
		if seen < want {
			return fmt.Errorf("stale read on %s: saw %d rows, %d had completed", owner, seen, want)
		}
		pos, err := query(ctx, owner, "SELECT pg_current_wal_lsn()")
		if err != nil {
			return err
		}
		lsn, err := pin.ParseLSN(pos)
		if err != nil {
			return err
		}
		completed.Add(1)
		if owner == pin.Green {
			onGreen.Add(1)
		}
		return store.Complete(ctx, tenant, tx, lsn)
	}
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if err := write(fmt.Sprintf("%s-%d-%d", tenant, w, i)); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	defer wg.Wait()
	var once sync.Once
	halt := func() { once.Do(func() { close(stop) }) }
	defer halt()

	waitFor := func(n *atomic.Int64, min int64) {
		for n.Load() < min {
			if t.Failed() || ctx.Err() != nil {
				t.FailNow()
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitFor(&completed, 20)
	target.Store(pin.Green)

	released := 0
	for range 30 {
		n, err := release.Once(ctx, operator, slots{})
		if err != nil {
			t.Fatal(err)
		}
		released += n
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("4 writers, ramp set to green: %d pins released by 30 ordinary passes, %d writes on green", released, onGreen.Load())

	start := time.Now()
	if err := release.Drain(ctx, operator, tenant, slots{}, 30*time.Second, 20*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	t.Logf("drained in %s", time.Since(start).Round(time.Millisecond))
	waitFor(&onGreen, 20)
	halt()
	wg.Wait()
	t.Logf("%d writes completed, %d on green, no stale reads", completed.Load(), onGreen.Load())
}
