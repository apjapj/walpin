package pin_test

import (
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/pin/pintest"
)

func TestMemoryConformance(t *testing.T) {
	pintest.Run(t, func(t *testing.T, minHold time.Duration, now func() time.Time) (pin.Store, pin.Store) {
		s := pin.NewMemory(minHold, now)
		return s, s.Join()
	})
}
