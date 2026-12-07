package proxy

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
)

func TestRetrier(t *testing.T) {
	down := errors.New("down")
	for name, final := range map[string]error{"recorded": nil, "already gone": pin.ErrUnknownToken} {
		t.Run(name, func(t *testing.T) {
			r := newRetrier()
			r.first, r.most = time.Millisecond, 2*time.Millisecond
			var calls atomic.Int32
			result := make(chan error, 1)
			r.add(time.Second, func(context.Context) error {
				if calls.Add(1) < 4 {
					return down
				}
				return final
			}, func(err error) { result <- err })
			select {
			case err := <-result:
				if err != nil || calls.Load() != 4 {
					t.Fatalf("after %d calls: %v", calls.Load(), err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("still pending")
			}
			r.close()
			if n := r.pending.Load(); n != 0 {
				t.Fatalf("%d pending", n)
			}
		})
	}
	t.Run("close gives up after one more attempt", func(t *testing.T) {
		r := newRetrier()
		r.first = time.Hour
		var calls atomic.Int32
		var last error
		r.add(time.Second, func(context.Context) error { calls.Add(1); return down }, func(err error) { last = err })
		r.close()
		if calls.Load() != 1 || !errors.Is(last, down) {
			t.Fatalf("%d calls, %v", calls.Load(), last)
		}
		r.add(time.Second, func(context.Context) error { t.Error("ran after close"); return nil }, func(error) {})
		r.close()
	})
}
