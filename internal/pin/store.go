// Package pin tracks which cluster currently owns a tenant.
package pin

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"
)

// Cluster names one side of the migration.
type Cluster string

const (
	Blue  Cluster = "blue"
	Green Cluster = "green"
)

var (
	// ErrUnknownToken means the transaction was never begun or already finished.
	ErrUnknownToken = errors.New("unknown transaction token")
	// ErrDraining means the tenant already has a drain running.
	ErrDraining = errors.New("tenant is already draining")
	// ErrFenced means this holder was condemned. It can never run another
	// transaction; the process must restart with a new store handle.
	ErrFenced = errors.New("holder is fenced")
	// ErrStaleStore means a cluster has already seen a newer pin store than
	// this one, or a different one.
	ErrStaleStore = errors.New("pin store is older than one already seen")
	// ErrNotCondemned means Reap was called for a holder that was not condemned.
	ErrNotCondemned = errors.New("holder is not condemned")
)

// HolderID identifies one store handle, that is, one run of one proxy.
type HolderID string

// NewHolderID returns a random identifier.
func NewHolderID() HolderID { return HolderID(rand.Text()) }

// Token identifies one in-flight transaction.
type Token uint64

// DrainID identifies one drain, so that a drain whose lease expired cannot end a
// later one.
type DrainID uint64

// Store keeps pins. Implementations must be safe for concurrent use, and every
// one must pass the tests in package pintest.
type Store interface {
	// Begin atomically creates or reads the tenant's pin and marks a
	// transaction in flight. preferred is used only when no pin exists;
	// callers must run the transaction on the returned cluster. While the
	// tenant is draining, Begin waits for the drain to end or ctx to be done.
	// A caller must not Begin again for a tenant it already holds a token for:
	// during a drain that waits on itself.
	Begin(ctx context.Context, tenant string, preferred Cluster) (Cluster, Token, error)

	// Complete finishes a transaction, recording the owner's WAL position read
	// after it ended. If that position cannot be read, do not call Complete:
	// the pin then stays in flight until a reaper has checked the transaction.
	Complete(ctx context.Context, tenant string, t Token, lsn LSN) error

	// CompleteRead finishes a transaction that wrote nothing. It does not move
	// the pin's position or restart its hold.
	CompleteRead(ctx context.Context, tenant string, t Token) error

	// Release drops every pin owned by owner that is not draining, has nothing
	// in flight, has been held long enough, and whose writes the other cluster
	// has confirmed. It returns the number of pins dropped.
	Release(ctx context.Context, owner Cluster, confirmed LSN) (int, error)

	// StartDrain holds new transactions for a tenant for at most lease and
	// returns its pin's owner. pinned is false, and nothing is held, if the
	// tenant has no pin. The lease frees the tenant if the drainer dies.
	StartDrain(ctx context.Context, tenant string, lease time.Duration) (id DrainID, owner Cluster, pinned bool, err error)

	// FinishDrain drops the draining pin if the drain's lease is still live,
	// nothing is in flight and the other cluster has confirmed its writes. The
	// minimum hold does not apply.
	FinishDrain(ctx context.Context, tenant string, id DrainID, confirmed LSN) (bool, error)

	// CancelDrain ends the drain, leaving the tenant pinned where it was. It
	// does nothing if that drain is no longer current.
	CancelDrain(ctx context.Context, tenant string, id DrainID) error

	// Holder returns this handle's identifier. Transactions begun through the
	// handle are recorded under it.
	Holder() HolderID

	// Heartbeat renews this holder's lease. A holder that has never sent one is
	// never condemned, so a proxy must send one before its first Begin. It
	// returns ErrFenced once the holder is condemned.
	Heartbeat(ctx context.Context, ttl time.Duration) error

	// Condemn permanently refuses every holder whose lease has expired, and
	// returns all condemned holders not yet reaped. A condemned holder's Begin
	// and Heartbeat return ErrFenced.
	Condemn(ctx context.Context) ([]HolderID, error)

	// Reap clears a condemned holder's in-flight records, treating each as a
	// write that ended at the given position on its pin's owner. Call it only
	// after the holder has been fenced on both clusters, with positions read
	// after fencing. It returns the number of records cleared.
	Reap(ctx context.Context, holder HolderID, at map[Cluster]LSN) (int, error)
}

// Epoch identifies which server a store call reached: a PostgreSQL system
// identifier and timeline. A promoted standby has a higher timeline than the
// server it replaced.
type Epoch struct {
	System   string
	Timeline int32
}

// Epochal is implemented by stores that can say which server answered.
type Epochal interface {
	// BeginEpoch is Begin, also returning the epoch of the server that recorded
	// the transaction.
	BeginEpoch(ctx context.Context, tenant string, preferred Cluster) (Cluster, Token, Epoch, error)
	// Epoch returns the epoch of the server a call reaches now.
	Epoch(ctx context.Context) (Epoch, error)
}

// StoreRecord is what one cluster has recorded about the pin store.
type StoreRecord struct {
	// Recorded is false until a runner has recorded a store.
	Recorded         bool
	System           string
	Claimed, Settled int32
	// Older counts connections still entered under a timeline lower than the
	// one asked about.
	Older int
}

// State says in a few words how a cluster treats transactions of epoch e.
func (r StoreRecord) State(e Epoch) string {
	switch {
	case !r.Recorded:
		return "not recorded yet"
	case r.System != e.System || e.Timeline < r.Claimed:
		return "out of date, refused"
	case e.Timeline <= r.Settled:
		return "current"
	case r.Older > 0:
		return fmt.Sprintf("waiting for older connections (%d)", r.Older)
	}
	return "waiting for the runner"
}

// PinInfo describes one pinned tenant.
type PinInfo struct {
	Tenant string
	Owner  Cluster
	// LSN is the owner's WAL position the other cluster must confirm before the
	// pin can be released. Zero means no write is waiting.
	LSN LSN
	// LastWrite is zero if the tenant has not written since it was pinned.
	LastWrite time.Time
	InFlight  int
	// DrainUntil is the end of a running drain's lease, or zero.
	DrainUntil time.Time
}

// HolderInfo describes one proxy that has registered with the store.
type HolderInfo struct {
	ID        HolderID
	Until     time.Time
	Condemned bool
	Reaped    bool
	InFlight  int
	// OldestBegan is when the oldest transaction still in flight began, or zero.
	OldestBegan time.Time
	// Version is the proxy's walpin version, or "" if it does not say (before 0.44, or SQLite).
	Version string
}

// Snapshot is a read of everything in a store, for operators.
type Snapshot struct {
	Pins    []PinInfo
	Holders []HolderInfo
}

// Inspector is implemented by stores that can be read as a whole.
type Inspector interface {
	Snapshot(ctx context.Context) (Snapshot, error)
}

// Busy is implemented by stores that can count one tenant's transactions in
// flight without reading everything.
type Busy interface {
	InFlight(ctx context.Context, tenant string) (int, error)
}
