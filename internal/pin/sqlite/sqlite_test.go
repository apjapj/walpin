package sqlite

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/pin/pintest"
)

func mustOpen(t *testing.T, path string, minHold time.Duration, now func() time.Time) *Store {
	t.Helper()
	s, err := Open(context.Background(), path, minHold, now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func newFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pins.db")
	if err := Init(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestConformance(t *testing.T) {
	pintest.Run(t, func(t *testing.T, minHold time.Duration, now func() time.Time) (pin.Store, pin.Store) {
		path := newFile(t)
		return mustOpen(t, path, minHold, now), mustOpen(t, path, minHold, now)
	})
}

func TestMissingOrEmptyFileIsNotAnEmptyStore(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "pins.db")
	if _, err := Open(ctx, path, 0, nil); err == nil {
		t.Fatal("opened a missing file")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("Open created the file: %v", err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, path, 0, nil); err == nil {
		t.Fatal("opened an empty file")
	}
	if err := Init(ctx, path); err == nil {
		t.Fatal("Init overwrote an existing file")
	}
}

// A process killed without warning must leave its pins and in-flight
// transaction behind.
func TestPinsSurviveKill(t *testing.T) {
	ctx := context.Background()
	if path := os.Getenv("WALPIN_KILL_HELPER"); path != "" {
		s := mustOpen(t, path, 0, nil)
		_, done, err := s.Begin(ctx, "written", pin.Blue)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Complete(ctx, "written", done, 500); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.Begin(ctx, "running", pin.Blue); err != nil {
			t.Fatal(err)
		}
		syscall.Kill(os.Getpid(), syscall.SIGKILL)
		select {}
	}
	path := newFile(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestPinsSurviveKill$")
	cmd.Env = append(os.Environ(), "WALPIN_KILL_HELPER="+path)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("helper was not killed: %v\n%s", err, out)
	}
	s := mustOpen(t, path, 0, nil)
	if n, err := s.Release(ctx, pin.Blue, 499); n != 0 || err != nil {
		t.Fatalf("released %d, %v", n, err)
	}
	if n, err := s.Release(ctx, pin.Blue, 1000); n != 1 || err != nil {
		t.Fatalf("released %d, %v; want only the completed write's pin", n, err)
	}
	if owner, _, err := s.Begin(ctx, "running", pin.Green); owner != pin.Blue || err != nil {
		t.Fatalf("unfinished transaction's pin: %s, %v", owner, err)
	}
}

func BenchmarkBeginComplete(b *testing.B) {
	ctx := context.Background()
	path := filepath.Join(b.TempDir(), "pins.db")
	if err := Init(ctx, path); err != nil {
		b.Fatal(err)
	}
	s, err := Open(ctx, path, 0, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	for i := 0; b.Loop(); i++ {
		_, tx, err := s.Begin(ctx, "acme", pin.Blue)
		if err != nil {
			b.Fatal(err)
		}
		if err := s.Complete(ctx, "acme", tx, pin.LSN(i)); err != nil {
			b.Fatal(err)
		}
	}
}

// Many concurrent writers share commits; each must still get its own result,
// and a write that fails must not undo its neighbours.
func TestGroupCommit(t *testing.T) {
	ctx := context.Background()
	s := mustOpen(t, newFile(t), 0, nil)
	const n = 64
	errs := make(chan error, 2*n)
	for i := 0; i < n; i++ {
		go func() {
			_, tok, err := s.Begin(ctx, "acme", pin.Blue)
			if err != nil {
				errs <- err
				errs <- nil
				return
			}
			errs <- s.Complete(ctx, "acme", tok, 10)
			// A token that does not exist fails alone.
			if err := s.Complete(ctx, "acme", pin.Token(1<<40), 10); err != pin.ErrUnknownToken {
				errs <- err
				return
			}
			errs <- nil
		}()
	}
	for i := 0; i < 2*n; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Begin(ctx, "acme", pin.Blue); err == nil {
		t.Fatal("write after Close succeeded")
	}
}

func TestSnapshot(t *testing.T) {
	ctx := context.Background()
	s := mustOpen(t, newFile(t), 0, nil)
	snap, err := s.Snapshot(ctx)
	if err != nil || len(snap.Pins) != 0 || len(snap.Holders) != 0 {
		t.Fatalf("empty store: %+v %v", snap, err)
	}
	if err := s.Heartbeat(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
	_, tok, err := s.Begin(ctx, "acme", pin.Green)
	if err != nil {
		t.Fatal(err)
	}
	snap, err = s.Snapshot(ctx)
	if err != nil || len(snap.Pins) != 1 {
		t.Fatalf("one pin: %+v %v", snap, err)
	}
	if p := snap.Pins[0]; p.Tenant != "acme" || p.Owner != pin.Green || p.InFlight != 1 || p.LSN != 0 || !p.LastWrite.IsZero() {
		t.Fatalf("pin while in flight: %+v", p)
	}
	if h := snap.Holders[0]; h.ID != s.Holder() || h.InFlight != 1 || h.Condemned || h.Reaped {
		t.Fatalf("holder: %+v", h)
	}
	if err := s.Complete(ctx, "acme", tok, 4096); err != nil {
		t.Fatal(err)
	}
	snap, _ = s.Snapshot(ctx)
	if p := snap.Pins[0]; p.InFlight != 0 || p.LSN != 4096 || p.LastWrite.IsZero() {
		t.Fatalf("pin after a write: %+v", p)
	}
}
