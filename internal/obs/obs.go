// Package obs reports what a store holds, for the status command and for
// Prometheus. Nothing here names a tenant in metrics: they are aggregates.
package obs

import (
	"context"
	"crypto/subtle"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/apjapj/walpin/internal/pin"
)

// Positions is how far the other cluster has confirmed each owner's WAL.
type Positions interface {
	Confirmed(ctx context.Context, owner pin.Cluster) (pin.LSN, error)
}

// Slot is the state of one replication slot.
type Slot struct {
	Retained     uint64 // bytes of WAL it keeps the server from removing
	Active, Lost bool
}

// Slots reads each owner's replication slot.
type Slots interface {
	Slot(ctx context.Context, owner pin.Cluster) (Slot, error)
}

// StoreRecords reads what each cluster has recorded about the pin store.
type StoreRecords interface {
	StoreRecord(ctx context.Context, cluster pin.Cluster, timeline int32) (pin.StoreRecord, error)
}

// StoreStatus is the pin store's epoch and how each cluster treats it.
type StoreStatus struct {
	Epoch pin.Epoch
	// Records and Errs are empty without connection strings.
	Records map[pin.Cluster]pin.StoreRecord
	Errs    map[pin.Cluster]error
}

// ReadStore returns nil for a store that has no epoch, such as SQLite.
func ReadStore(ctx context.Context, store, clusters any) (*StoreStatus, error) {
	es, ok := store.(pin.Epochal)
	if !ok {
		return nil, nil
	}
	e, err := es.Epoch(ctx)
	if err != nil {
		return nil, err
	}
	out := &StoreStatus{Epoch: e, Records: map[pin.Cluster]pin.StoreRecord{}, Errs: map[pin.Cluster]error{}}
	if r, ok := clusters.(StoreRecords); ok {
		for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
			if rec, err := r.StoreRecord(ctx, c, e.Timeline); err != nil {
				out.Errs[c] = err
			} else {
				out.Records[c] = rec
			}
		}
	}
	return out, nil
}

func (s *StoreStatus) writeMetrics(w io.Writer) {
	fmt.Fprintln(w, "# HELP walpin_store_timeline Timeline of the PostgreSQL pin store server reached.")
	fmt.Fprintln(w, "# TYPE walpin_store_timeline gauge")
	fmt.Fprintf(w, "walpin_store_timeline %d\n", s.Epoch.Timeline)
	if len(s.Records)+len(s.Errs) == 0 {
		return
	}
	fmt.Fprintln(w, "# HELP walpin_store_accepted Whether a cluster runs transactions of that server. 1 also before anything is recorded.")
	fmt.Fprintln(w, "# TYPE walpin_store_accepted gauge")
	for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
		v := 0
		if r, ok := s.Records[c]; ok {
			if state := r.State(s.Epoch); state == "current" || !r.Recorded {
				v = 1
			}
		}
		fmt.Fprintf(w, "walpin_store_accepted{cluster=%q} %d\n", c, v)
	}
}

// Source is what the metrics are computed from. Positions may be nil.
type Source struct {
	// Ready says why this process should get no new work, or nil if it may.
	// A nil function means it is always ready.
	Ready     func() error
	Store     pin.Inspector
	Positions Positions
	Now       func() time.Time
	// Extra writes more metric lines, for example the proxy's counters.
	Extra func(w io.Writer)
	// Token, if set, must be sent to read /metrics: "Authorization: Bearer TOKEN".
	// /healthz and /readyz stay open; they say ok or why not, nothing else.
	Token string
}

// ReadToken reads a token file: one line, at least 16 characters, no spaces.
func ReadToken(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	t := strings.TrimSpace(string(b))
	if len(t) < 16 || strings.ContainsAny(t, " \t\r\n") {
		return "", fmt.Errorf("%s: a token is one line of at least 16 characters without spaces", path)
	}
	return t, nil
}

// authorized compares in constant time, so that the answer's timing does not
// give the token away a character at a time.
func (s Source) authorized(r *http.Request) bool {
	if s.Token == "" {
		return true
	}
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(got), []byte(s.Token)) == 1
}

// Waiting says, for each owner, the largest number of bytes of WAL that a pin's
// release is still waiting for, given the confirmed positions. A pin with
// nothing to wait for counts as zero. Owners whose position is unknown are
// missing.
func Waiting(snap pin.Snapshot, confirmed map[pin.Cluster]pin.LSN) map[pin.Cluster]uint64 {
	out := map[pin.Cluster]uint64{}
	for _, p := range snap.Pins {
		c, ok := confirmed[p.Owner]
		if !ok {
			continue
		}
		var w uint64
		if p.LSN > c {
			w = uint64(p.LSN - c)
		}
		if w > out[p.Owner] {
			out[p.Owner] = w
		}
	}
	for c := range confirmed {
		if _, ok := out[c]; !ok {
			out[c] = 0
		}
	}
	return out
}

// Confirmed reads both owners' positions, leaving out one that cannot be read.
func Confirmed(ctx context.Context, p Positions) (map[pin.Cluster]pin.LSN, map[pin.Cluster]error) {
	out, errs := map[pin.Cluster]pin.LSN{}, map[pin.Cluster]error{}
	if p == nil {
		return out, errs
	}
	for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
		if v, err := p.Confirmed(ctx, c); err != nil {
			errs[c] = err
		} else {
			out[c] = v
		}
	}
	return out, errs
}

// WriteMetrics writes the Prometheus text format.
func (s Source) WriteMetrics(ctx context.Context, w io.Writer) error {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	snap, err := s.Store.Snapshot(ctx)
	if err != nil {
		return err
	}
	confirmed, errs := Confirmed(ctx, s.Positions)
	t := now()

	fmt.Fprintln(w, "# HELP walpin_pins Tenants currently pinned, by owning cluster.")
	fmt.Fprintln(w, "# TYPE walpin_pins gauge")
	count := map[pin.Cluster]int{pin.Blue: 0, pin.Green: 0}
	inflight := map[pin.Cluster]int{}
	oldest := map[pin.Cluster]float64{}
	waiting := 0
	for _, p := range snap.Pins {
		count[p.Owner]++
		inflight[p.Owner] += p.InFlight
		if !p.LastWrite.IsZero() {
			if age := t.Sub(p.LastWrite).Seconds(); age > oldest[p.Owner] {
				oldest[p.Owner] = age
			}
		}
		if p.LSN != 0 {
			waiting++
		}
	}
	for _, c := range sortedClusters(count) {
		fmt.Fprintf(w, "walpin_pins{owner=%q} %d\n", c, count[c])
	}
	fmt.Fprintln(w, "# HELP walpin_pins_with_writes Pins that still carry a write position to be confirmed.")
	fmt.Fprintln(w, "# TYPE walpin_pins_with_writes gauge")
	fmt.Fprintf(w, "walpin_pins_with_writes %d\n", waiting)
	fmt.Fprintln(w, "# HELP walpin_transactions_in_flight Transactions the store has begun and not finished.")
	fmt.Fprintln(w, "# TYPE walpin_transactions_in_flight gauge")
	for _, c := range sortedClusters(count) {
		fmt.Fprintf(w, "walpin_transactions_in_flight{owner=%q} %d\n", c, inflight[c])
	}
	fmt.Fprintln(w, "# HELP walpin_oldest_pin_write_age_seconds Age of the oldest last write among pins, by owner.")
	fmt.Fprintln(w, "# TYPE walpin_oldest_pin_write_age_seconds gauge")
	for _, c := range sortedClusters(count) {
		fmt.Fprintf(w, "walpin_oldest_pin_write_age_seconds{owner=%q} %.3f\n", c, oldest[c])
	}
	if s.Positions != nil {
		fmt.Fprintln(w, "# HELP walpin_release_wait_bytes WAL bytes the slowest pin of an owner is still waiting for the other cluster to confirm.")
		fmt.Fprintln(w, "# TYPE walpin_release_wait_bytes gauge")
		wait := Waiting(snap, confirmed)
		for _, c := range sortedClusters(count) {
			if v, ok := wait[c]; ok {
				fmt.Fprintf(w, "walpin_release_wait_bytes{owner=%q} %d\n", c, v)
			}
		}
		fmt.Fprintln(w, "# HELP walpin_slot_readable Whether the replication slot that confirms an owner's WAL could be read.")
		fmt.Fprintln(w, "# TYPE walpin_slot_readable gauge")
		for _, c := range sortedClusters(count) {
			v := 1
			if errs[c] != nil {
				v = 0
			}
			fmt.Fprintf(w, "walpin_slot_readable{owner=%q} %d\n", c, v)
		}
	}
	if slots, ok := s.Positions.(Slots); ok {
		writeSlots(ctx, w, slots)
	}
	var live, expired, condemned int
	for _, h := range snap.Holders {
		switch {
		case h.Reaped:
		case h.Condemned:
			condemned++
		case h.Until.Before(t):
			expired++
		default:
			live++
		}
	}
	fmt.Fprintln(w, "# HELP walpin_holders Proxies known to the store, by state. Reaped ones are not counted.")
	fmt.Fprintln(w, "# TYPE walpin_holders gauge")
	fmt.Fprintf(w, "walpin_holders{state=\"live\"} %d\n", live)
	fmt.Fprintf(w, "walpin_holders{state=\"expired\"} %d\n", expired)
	fmt.Fprintf(w, "walpin_holders{state=\"condemned\"} %d\n", condemned)
	st, err := ReadStore(ctx, s.Store, s.Positions)
	if err != nil {
		return err
	}
	if st != nil {
		st.writeMetrics(w)
	}
	// A proxy that is stuck, hung or condemned, shows as a transaction that only
	// gets older.
	age := map[string]float64{"live": 0, "condemned": 0}
	for _, h := range snap.Holders {
		if h.OldestBegan.IsZero() {
			continue
		}
		state := "live"
		if h.Condemned {
			state = "condemned"
		}
		age[state] = max(age[state], t.Sub(h.OldestBegan).Seconds())
	}
	fmt.Fprintln(w, "# HELP walpin_oldest_transaction_age_seconds Age of the oldest transaction in flight, by the state of its proxy.")
	fmt.Fprintln(w, "# TYPE walpin_oldest_transaction_age_seconds gauge")
	for _, state := range []string{"condemned", "live"} {
		fmt.Fprintf(w, "walpin_oldest_transaction_age_seconds{state=%q} %.3f\n", state, age[state])
	}
	if s.Extra != nil {
		s.Extra(w)
	}
	return nil
}

// writeSlots leaves out a slot that cannot be read: a missing series is not a
// backlog of zero. A lost slot has no retained bytes, for the same reason.
func writeSlots(ctx context.Context, w io.Writer, s Slots) {
	var retained, active, lost []string
	flag := map[bool]int{true: 1}
	for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
		v, err := s.Slot(ctx, c)
		if err != nil {
			continue
		}
		if !v.Lost {
			retained = append(retained, fmt.Sprintf("walpin_slot_retained_bytes{owner=%q} %d", c, v.Retained))
		}
		active = append(active, fmt.Sprintf("walpin_slot_active{owner=%q} %d", c, flag[v.Active]))
		lost = append(lost, fmt.Sprintf("walpin_slot_lost{owner=%q} %d", c, flag[v.Lost]))
	}
	for _, m := range []struct {
		name, help string
		lines      []string
	}{
		{"walpin_slot_retained_bytes", "WAL the owner's replication slot keeps the server from removing.", retained},
		{"walpin_slot_active", "Whether the other cluster is connected to the owner's slot.", active},
		{"walpin_slot_lost", "Whether the server has removed WAL the owner's slot needed: it cannot be used again.", lost},
	} {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n", m.name, m.help, m.name)
		for _, l := range m.lines {
			fmt.Fprintln(w, l)
		}
	}
}

func sortedClusters[V any](m map[pin.Cluster]V) []pin.Cluster {
	out := make([]pin.Cluster, 0, len(m))
	for c := range m {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Handler serves WriteMetrics at /metrics, and for load balancers and
// orchestrators /healthz (the process answers) and /readyz (see Ready).
func (s Source) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if s.Ready != nil {
			if err := s.Ready(); err != nil {
				http.Error(w, "not ready: "+err.Error(), http.StatusServiceUnavailable)
				return
			}
		}
		io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		if !s.authorized(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="walpin metrics"`)
			http.Error(w, "walpin: /metrics needs the token of -metrics-token-file", http.StatusUnauthorized)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		var buf bufWriter
		if err := s.WriteMetrics(ctx, &buf); err != nil {
			http.Error(w, "walpin: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		w.Write(buf.b)
	})
	return mux
}

type bufWriter struct{ b []byte }

func (w *bufWriter) Write(p []byte) (int, error) { w.b = append(w.b, p...); return len(p), nil }

// Serve serves the handler on addr until ctx is done, over plain HTTP. Source.Token
// protects /metrics; without one it should be loopback or a private network.
func Serve(ctx context.Context, addr string, h http.Handler) (net.Addr, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(ln)
	go func() { <-ctx.Done(); srv.Close() }()
	return ln.Addr(), nil
}
