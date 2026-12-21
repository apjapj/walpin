package proxy

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
)

// slowLSN is a cluster whose position only goes up and takes a while to read.
type slowLSN struct {
	pos      atomic.Uint64
	inFlight atomic.Int32
	most     atomic.Int32
	fail     atomic.Bool
}

func (c *slowLSN) CurrentLSN(ctx context.Context, _ pin.Cluster) (pin.LSN, error) {
	n := c.inFlight.Add(1)
	defer c.inFlight.Add(-1)
	for {
		m := c.most.Load()
		if n <= m || c.most.CompareAndSwap(m, n) {
			break
		}
	}
	v := c.pos.Load() // read at the start: the earliest a real read could see
	time.Sleep(2 * time.Millisecond)
	if c.fail.Load() {
		return 0, errors.New("down")
	}
	return pin.LSN(v), nil
}

// Every caller gets a position at or after the "commit" it made just before
// asking, although far fewer reads are made than calls, and never two at once
// on one cluster.
func TestSharedLSN(t *testing.T) {
	src := &slowLSN{}
	s := &sharedLSN{src: src, timeout: time.Second}
	const callers, each = 64, 40
	var wg sync.WaitGroup
	var bad atomic.Int64
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range each {
				commit := src.pos.Add(1) // the transaction commits here
				got, err := s.CurrentLSN(context.Background(), pin.Blue)
				if err != nil || uint64(got) < commit {
					bad.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("%d callers got a position from before their commit", bad.Load())
	}
	if src.most.Load() != 1 {
		t.Fatalf("%d reads at once on one cluster", src.most.Load())
	}
	reads, calls := s.reads.Load(), s.callers.Load()
	if calls != callers*each || reads*4 > calls {
		t.Fatalf("%d reads for %d calls: not shared", reads, calls)
	}
	t.Logf("%d reads answered %d calls", reads, calls)

	// An error reaches the callers of that read only; the next read is new.
	src.fail.Store(true)
	if _, err := s.CurrentLSN(context.Background(), pin.Green); err == nil {
		t.Fatal("no error")
	}
	src.fail.Store(false)
	if _, err := s.CurrentLSN(context.Background(), pin.Green); err != nil {
		t.Fatal(err)
	}
	// A caller that gives up does not stop the read for the others.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.CurrentLSN(ctx, pin.Blue); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller: %v", err)
	}
	if _, err := s.CurrentLSN(context.Background(), pin.Blue); err != nil {
		t.Fatal(err)
	}
}
