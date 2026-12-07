package reap

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
)

type fencer map[pin.Cluster]pin.LSN

func (f fencer) Fence(_ context.Context, c pin.Cluster, _ pin.HolderID) (pin.LSN, error) {
	lsn, ok := f[c]
	if !ok {
		return 0, errors.New("transaction still running")
	}
	return lsn, nil
}

func TestOnceNeedsBothFences(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1000, 0)
	dead := pin.NewMemory(0, func() time.Time { return now })
	alive := dead.Join()
	if err := dead.Heartbeat(ctx, time.Second); err != nil {
		t.Fatal(err)
	}
	if _, _, err := dead.Begin(ctx, "acme", pin.Blue); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)

	for _, f := range []fencer{{}, {pin.Blue: 70}, {pin.Green: 70}} {
		if n, err := Once(ctx, alive, f); n != 0 || err == nil {
			t.Fatalf("%v: cleared %d, err %v", f, n, err)
		}
	}
	if n, err := Once(ctx, alive, fencer{pin.Blue: 70, pin.Green: 5}); n != 1 || err != nil {
		t.Fatalf("cleared %d, %v", n, err)
	}
	// The pin now waits for the position read after the fence on its owner.
	if n, _ := alive.Release(ctx, pin.Blue, 69); n != 0 {
		t.Fatal("released before the fence position was confirmed")
	}
	if n, _ := alive.Release(ctx, pin.Blue, 70); n != 1 {
		t.Fatal("not released")
	}
	if n, err := Once(ctx, alive, fencer{}); n != 0 || err != nil {
		t.Fatalf("reaped holder returned: %d, %v", n, err)
	}
}
