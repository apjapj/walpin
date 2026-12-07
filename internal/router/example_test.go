package router_test

import (
	"context"
	"fmt"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/router"
)

// A tenant written on blue stays there during a ramp to 100% green until green
// has confirmed that write.
func Example() {
	store := pin.NewMemory(0, time.Now)

	begin := func(percent int) (pin.Cluster, pin.Token) {
		owner, tx, err := store.Begin(context.Background(), "acme", router.Preferred("orders-v2", "acme", percent))
		if err != nil {
			panic(err)
		}
		return owner, tx
	}

	owner, tx := begin(0)
	fmt.Println("first write:", owner)

	// Run the transaction on owner, then read pg_current_wal_lsn() there.
	lsn, err := pin.ParseLSN("0/1A2B3C0")
	if err != nil {
		panic(err)
	}
	if err := store.Complete(context.Background(), "acme", tx, lsn); err != nil {
		panic(err)
	}

	owner, tx = begin(100)
	fmt.Println("ramp at 100%, still pinned:", owner)
	if err := store.Complete(context.Background(), "acme", tx, lsn); err != nil {
		panic(err)
	}

	// confirmed_flush_lsn of the slot on blue that feeds green.
	released, err := store.Release(context.Background(), pin.Blue, lsn)
	if err != nil {
		panic(err)
	}
	fmt.Println("pins released:", released)

	owner, _ = begin(100)
	fmt.Println("next write:", owner)

	// Output:
	// first write: blue
	// ramp at 100%, still pinned: blue
	// pins released: 1
	// next write: green
}
