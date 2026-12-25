package release

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
)

// moving is a confirmed position that a test moves while a drain waits.
type moving struct {
	mu  sync.Mutex
	lsn pin.LSN
}

func (m *moving) Confirmed(context.Context, pin.Cluster) (pin.LSN, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lsn, nil
}

func (m *moving) set(l pin.LSN) {
	m.mu.Lock()
	m.lsn = l
	m.mu.Unlock()
}

// A drain says how long it waited for the transaction in flight and how long,
// after that, for replication.
func TestDrainTimes(t *testing.T) {
	const txn, lag = 150 * time.Millisecond, 250 * time.Millisecond
	s := pin.NewMemory(time.Hour, nil)
	_, running := begin(t, s, pin.Blue)
	pos := &moving{lsn: 10}
	go func() {
		time.Sleep(txn)
		if err := s.Complete(context.Background(), "acme", running, 50); err != nil {
			t.Error(err)
		}
		time.Sleep(lag)
		pos.set(50)
	}()
	times, err := DrainTimed(context.Background(), s, "acme", pos, 10*time.Second, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	// Each wait is at least what the test made it; the bound above is loose, for a busy machine.
	if times.Transactions < txn-20*time.Millisecond || times.Transactions > txn+lag/2 {
		t.Errorf("transactions: %v, want about %v", times.Transactions, txn)
	}
	if times.Replication < lag/2 {
		t.Errorf("replication: %v, want about %v", times.Replication, lag)
	}
	if times.Total() < txn+lag-20*time.Millisecond {
		t.Errorf("total %v is less than the %v the drain had to wait", times.Total(), txn+lag)
	}
}

// A drain that gives up still says how far it got: here it never saw the
// transaction end.
func TestDrainTimesOfAFailedDrain(t *testing.T) {
	s := pin.NewMemory(time.Hour, nil)
	begin(t, s, pin.Blue)
	times, err := DrainTimed(context.Background(), s, "acme", &moving{lsn: 1000}, 50*time.Millisecond, time.Millisecond)
	if err == nil {
		t.Fatal("the drain ended with a transaction in flight")
	}
	if times.Transactions < 40*time.Millisecond || times.Replication != 0 {
		t.Errorf("times of a drain that waited only for a transaction: %+v", times)
	}
}
