package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
)

// Writes share one SQLite transaction. A caller that gives up part-way must not
// disturb it: everyone else's write succeeds, and it gets only its own deadline.
func TestCancelledCallerDoesNotSpoilTheBatch(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "pins.db")
	if err := Init(ctx, path); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var wg sync.WaitGroup
	for w := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				c, cancel := ctx, context.CancelFunc(func() {})
				if w%2 == 0 {
					c, cancel = context.WithTimeout(ctx, time.Duration(i%50)*20*time.Microsecond)
				}
				_, tok, err := s.Begin(c, "acme", pin.Blue)
				cancel()
				if err == nil {
					err = s.CompleteRead(ctx, "acme", tok)
				}
				if err != nil && !(w%2 == 0 && errors.Is(err, context.DeadlineExceeded)) {
					t.Errorf("writer %d: %v", w, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}
