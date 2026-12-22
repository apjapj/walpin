package proxy

import (
	"errors"
	"strconv"
	"testing"
	"time"
)

// fakeAdmission refuses when full is set.
type fakeAdmission struct{ full bool }

func (f *fakeAdmission) RegisterSession(string) error {
	if f.full {
		return errors.New("full")
	}
	return nil
}
func (f *fakeAdmission) DeregisterSession(string) error { return nil }
func (f *fakeAdmission) GetErrorType(error) string      { return "limit" }

// The count behind walpin_proxy_client_connections is of logged-in clients: a refused login is not one, and a
// client that leaves is no longer one.
func TestClientConnectionsGauge(t *testing.T) {
	inv := &Inventory{pending: map[string]time.Time{}}
	fa := &fakeAdmission{}
	a := admission{Admission: fa, inv: inv}
	gauge := func() string { return strconv.FormatInt(inv.stats.clients.Load(), 10) }
	if g := gauge(); g != "0" {
		t.Fatalf("at start: %s", g)
	}
	one, two := "app"+serviceMark+"1", "app"+serviceMark+"2"
	if err := a.RegisterSession(one); err != nil {
		t.Fatal(err)
	}
	if err := a.RegisterSession(two); err != nil {
		t.Fatal(err)
	}
	fa.full = true
	if err := a.RegisterSession("app" + serviceMark + "3"); err == nil {
		t.Fatal("a full proxy admitted a client")
	}
	if g := gauge(); g != "2" {
		t.Fatalf("two logged in, one refused: %s", g)
	}
	a.DeregisterSession(one)
	a.DeregisterSession(two)
	if g := gauge(); g != "0" {
		t.Fatalf("after both left: %s", g)
	}
}
