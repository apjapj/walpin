package pin

import (
	"context"
	"fmt"
	"sync"
	"time"
)

type entry struct {
	owner      Cluster
	inFlight   map[Token]HolderID
	lsn        LSN
	lastWrite  time.Time
	drain      DrainID // zero when not draining
	drainUntil time.Time
	drainDone  chan struct{} // closed when the drain ends
}

type lease struct {
	until             time.Time
	condemned, reaped bool
}

type memoryCore struct {
	mu        sync.Mutex
	pins      map[string]*entry
	leases    map[HolderID]*lease
	nextToken Token
	nextDrain DrainID
	minHold   time.Duration
	now       func() time.Time
}

// Memory is an in-memory Store for tests and single-process use: pins are lost
// on restart and are not shared between processes.
type Memory struct {
	*memoryCore
	holder HolderID
}

var _ Store = (*Memory)(nil)

// NewMemory returns an empty store. A pin is held for at least minHold after its
// last completed write. now may be nil.
func NewMemory(minHold time.Duration, now func() time.Time) *Memory {
	if now == nil {
		now = time.Now
	}
	core := &memoryCore{pins: map[string]*entry{}, leases: map[HolderID]*lease{}, minHold: minHold, now: now}
	return &Memory{core, NewHolderID()}
}

// Join returns another handle on the same pins, with its own holder.
func (s *Memory) Join() *Memory { return &Memory{s.memoryCore, NewHolderID()} }

// Holder implements Store.
func (s *Memory) Holder() HolderID { return s.holder }

// endDrain wakes waiters. s.mu must be held.
func (e *entry) endDrain() {
	if e.drain != 0 {
		e.drain = 0
		close(e.drainDone)
	}
}

// draining reports whether e has a live drain, ending an expired one.
func (s *Memory) draining(e *entry) bool {
	if e.drain != 0 && !s.now().Before(e.drainUntil) {
		e.endDrain()
	}
	return e.drain != 0
}

// Begin implements Store.
func (s *Memory) Begin(ctx context.Context, tenant string, preferred Cluster) (Cluster, Token, error) {
	for {
		s.mu.Lock()
		if l := s.leases[s.holder]; l != nil && l.condemned {
			s.mu.Unlock()
			return "", 0, ErrFenced
		}
		e := s.pins[tenant]
		if e != nil && s.draining(e) {
			done, left := e.drainDone, e.drainUntil.Sub(s.now())
			s.mu.Unlock()
			select {
			case <-done:
				continue
			case <-time.After(left):
				continue
			case <-ctx.Done():
				return "", 0, fmt.Errorf("waiting for drain of %q: %w", tenant, ctx.Err())
			}
		}
		if e == nil {
			e = &entry{owner: preferred, inFlight: map[Token]HolderID{}}
			s.pins[tenant] = e
		}
		s.nextToken++
		t, owner := s.nextToken, e.owner
		e.inFlight[t] = s.holder
		s.mu.Unlock()
		return owner, t, nil
	}
}

func (s *Memory) finish(tenant string, t Token, wrote bool, lsn LSN) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.pins[tenant]
	if e == nil {
		return ErrUnknownToken
	}
	if _, ok := e.inFlight[t]; !ok {
		return ErrUnknownToken
	}
	delete(e.inFlight, t)
	if wrote {
		e.lsn = max(e.lsn, lsn)
		e.lastWrite = s.now()
	}
	return nil
}

// Complete implements Store.
func (s *Memory) Complete(_ context.Context, tenant string, t Token, lsn LSN) error {
	return s.finish(tenant, t, true, lsn)
}

// CompleteRead implements Store.
func (s *Memory) CompleteRead(_ context.Context, tenant string, t Token) error {
	return s.finish(tenant, t, false, 0)
}

// Release implements Store.
func (s *Memory) Release(_ context.Context, owner Cluster, confirmed LSN) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for tenant, e := range s.pins {
		if e.owner != owner || s.draining(e) || len(e.inFlight) > 0 || e.lsn > confirmed {
			continue
		}
		if s.now().Sub(e.lastWrite) < s.minHold {
			continue
		}
		delete(s.pins, tenant)
		n++
	}
	return n, nil
}

// StartDrain implements Store.
func (s *Memory) StartDrain(_ context.Context, tenant string, lease time.Duration) (DrainID, Cluster, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.pins[tenant]
	if e == nil {
		return 0, "", false, nil
	}
	if s.draining(e) {
		return 0, "", true, ErrDraining
	}
	s.nextDrain++
	e.drain, e.drainUntil, e.drainDone = s.nextDrain, s.now().Add(lease), make(chan struct{})
	return e.drain, e.owner, true, nil
}

// FinishDrain implements Store.
func (s *Memory) FinishDrain(_ context.Context, tenant string, id DrainID, confirmed LSN) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.pins[tenant]
	if e == nil || !s.draining(e) || e.drain != id || len(e.inFlight) > 0 || e.lsn > confirmed {
		return false, nil
	}
	delete(s.pins, tenant)
	e.endDrain()
	return true, nil
}

// CancelDrain implements Store.
func (s *Memory) CancelDrain(_ context.Context, tenant string, id DrainID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.pins[tenant]; e != nil && e.drain == id {
		e.endDrain()
	}
	return nil
}

// Heartbeat implements Store.
func (s *Memory) Heartbeat(_ context.Context, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.leases[s.holder]
	if l == nil {
		l = &lease{}
		s.leases[s.holder] = l
	}
	if l.condemned {
		return ErrFenced
	}
	l.until = s.now().Add(ttl)
	return nil
}

// Condemn implements Store.
func (s *Memory) Condemn(context.Context) ([]HolderID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []HolderID
	for h, l := range s.leases {
		if !s.now().Before(l.until) {
			l.condemned = true
		}
		if l.condemned && !l.reaped {
			out = append(out, h)
		}
	}
	return out, nil
}

// Reap implements Store.
func (s *Memory) Reap(_ context.Context, holder HolderID, at map[Cluster]LSN) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.leases[holder]
	if l == nil || !l.condemned {
		return 0, ErrNotCondemned
	}
	// Check every position first, so that a missing one changes nothing.
	for _, e := range s.pins {
		for _, h := range e.inFlight {
			if _, ok := at[e.owner]; h == holder && !ok {
				return 0, fmt.Errorf("no position for %s", e.owner)
			}
		}
	}
	n := 0
	for _, e := range s.pins {
		for t, h := range e.inFlight {
			if h == holder {
				delete(e.inFlight, t)
				e.lsn = max(e.lsn, at[e.owner])
				e.lastWrite = s.now()
				n++
			}
		}
	}
	l.reaped = true
	return n, nil
}

// InFlight implements Busy.
func (s *Memory) InFlight(_ context.Context, tenant string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.pins[tenant]; e != nil {
		return len(e.inFlight), nil
	}
	return 0, nil
}
