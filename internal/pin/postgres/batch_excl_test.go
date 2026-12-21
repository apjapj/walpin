package postgres

import "testing"

// A queue with a key never has two batches, or a batch and a direct call, on
// one tenant; a tenant's waiting calls go before a new direct one.
func TestQueueExclusiveByTenant(t *testing.T) {
	type req struct{ tenant string }
	q := newQueue(0, 4, func([]*req) {}, func(*req, error) {})
	q.key, q.busy, q.waiting = func(r *req) string { return r.tenant }, map[string]struct{}{}, map[string]int{}
	for _, tn := range []string{"a", "a", "b"} {
		q.add(&req{tn})
	}
	first := q.take()
	if len(first) != 3 {
		t.Fatalf("first batch: %d calls", len(first))
	}
	q.add(&req{"a"})
	q.add(&req{"c"})
	second := q.take()
	if len(second) != 1 || second[0].tenant != "c" {
		t.Fatalf("second batch should hold only c: %v", second)
	}
	if got := q.take(); len(got) != 0 {
		t.Fatalf("a is busy, nothing to take: %v", got)
	}
	for _, tn := range []string{"a", "b", "c"} {
		if _, ok := q.alone(tn); ok {
			t.Fatalf("%s is in a batch and went directly", tn)
		}
	}
	release, ok := q.alone("d")
	if !ok {
		t.Fatal("d is free and did not go directly, though batches of other tenants are running")
	}
	q.add(&req{"d"})
	if got := q.take(); len(got) != 0 {
		t.Fatalf("d has a direct call running: %v", got)
	}
	release()
	// The first batch ends, as a flusher does it.
	q.mu.Lock()
	for _, r := range first {
		delete(q.busy, q.key(r))
	}
	q.mu.Unlock()
	if _, ok := q.alone("a"); ok {
		t.Fatal("a call of a is waiting; a new one may not pass it")
	}
	if _, ok := q.alone("b"); !ok {
		t.Fatal("b is free again")
	}
	third := q.take()
	if len(third) != 2 {
		t.Fatalf("a and d were waiting: %v", third)
	}
	if len(q.waiting) != 0 || len(q.pending) != 0 {
		t.Fatalf("left over: %v %v", q.waiting, q.pending)
	}
}
