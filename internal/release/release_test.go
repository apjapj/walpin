package release

import (
	"context"
	"errors"
	"testing"

	"github.com/apjapj/walpin/internal/pin"
)

type positions map[pin.Cluster]pin.LSN

func (p positions) Confirmed(_ context.Context, c pin.Cluster) (pin.LSN, error) {
	lsn, ok := p[c]
	if !ok {
		return 0, errors.New("unreachable")
	}
	return lsn, nil
}

func TestOnceKeepsPinsOfUnreadableCluster(t *testing.T) {
	s := pin.NewMemory(0, nil)
	for tenant, c := range map[string]pin.Cluster{"a": pin.Blue, "b": pin.Green} {
		_, tx, _ := s.Begin(context.Background(), tenant, c)
		if err := s.Complete(context.Background(), tenant, tx, 10); err != nil {
			t.Fatal(err)
		}
	}
	n, err := Once(context.Background(), s, positions{pin.Green: 10})
	if n != 1 || err == nil {
		t.Fatalf("released %d, err %v; want 1 and an error", n, err)
	}
	if owner, _, _ := s.Begin(context.Background(), "a", pin.Green); owner != pin.Blue {
		t.Fatalf("a moved to %s while blue's position was unknown", owner)
	}
}
