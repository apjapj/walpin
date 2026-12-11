//go:build unix

package sqlite

import (
	"errors"
	"os"
	"syscall"
)

// gate orders the processes that share one pin file, so that none is starved.
//
// SQLite makes a process that wants the write lock poll for it, sleeping up to
// 100 ms between tries, while the process that holds it can take it again
// within microseconds. Under a steady stream of writes (the proxy) every other
// process (the runner, the heartbeat) loses each race, and gives up when its
// busy timeout ends. The gate is a turnstile of two flock locks beside the pin
// file: a writer takes the turn lock, then the write lock, then lets go of the
// turn lock. While one process waits for the write lock it holds the turn, so
// the holder cannot start another write until the waiter has had its turn.
// flock waits are blocking, not polling, and the kernel drops them if the
// process dies.
type gate struct{ turn, write *os.File }

func openGate(path string) (*gate, error) {
	g := &gate{}
	var err error
	if g.turn, err = os.OpenFile(path+".turn", os.O_CREATE|os.O_RDWR, 0o600); err != nil {
		return nil, err
	}
	if g.write, err = os.OpenFile(path+".gate", os.O_CREATE|os.O_RDWR, 0o600); err != nil {
		g.turn.Close()
		return nil, err
	}
	return g, nil
}

func flock(f *os.File, how int) error {
	for {
		err := syscall.Flock(int(f.Fd()), how)
		if err != syscall.EINTR {
			return err
		}
	}
}

// enter waits for this process's turn to write.
func (g *gate) enter() error {
	if err := flock(g.turn, syscall.LOCK_EX); err != nil {
		return err
	}
	defer flock(g.turn, syscall.LOCK_UN)
	return flock(g.write, syscall.LOCK_EX)
}

func (g *gate) leave() { flock(g.write, syscall.LOCK_UN) }

func (g *gate) close() error {
	return errors.Join(g.turn.Close(), g.write.Close())
}
