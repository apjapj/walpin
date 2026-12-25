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

// Beyond directMax a call goes directly only while nothing is queued or being
// written and the pool has a free connection.
func TestQueueRoom(t *testing.T) {
	type req struct{ tenant string }
	spare := true
	q := newQueue(0, 1, func([]*req) {}, func(*req, error) {})
	q.spare, q.eager = func() bool { return spare }, true
	if _, ok := q.alone("a"); !ok {
		t.Fatal("the first call is below directMax")
	}
	rb, ok := q.alone("b")
	if !ok {
		t.Fatal("the pool has a free connection and nothing is queued")
	}
	spare = false
	if _, ok := q.alone("c"); ok {
		t.Fatal("no free connection: c must queue")
	}
	spare = true
	q.add(&req{"c"})
	if _, ok := q.alone("d"); ok {
		t.Fatal("a call is queued: d must queue behind it")
	}
	rb()
	q0 := newQueue(0, 0, func([]*req) {}, func(*req, error) {})
	q0.spare = func() bool { return true }
	if _, ok := q0.alone("a"); ok {
		t.Fatal("directMax 0 batches everything")
	}
}

// A call whose caller stopped waiting is taken back out of the queue, so its
// retry is the only entry for it; one a flusher already has is not.
func TestQueueWithdraw(t *testing.T) {
	type req struct{ tenant string }
	q := newQueue(0, 4, func([]*req) {}, func(*req, error) {})
	q.key, q.busy, q.waiting = func(r *req) string { return r.tenant }, map[string]struct{}{}, map[string]int{}
	a, b, c := &req{"a"}, &req{"a"}, &req{"b"}
	for _, r := range []*req{a, b, c} {
		q.add(r)
	}
	if !q.withdraw(b) {
		t.Fatal("a queued call was not withdrawn")
	}
	if q.withdraw(b) {
		t.Fatal("withdrawn twice")
	}
	if q.waiting["a"] != 1 || q.waiting["b"] != 1 {
		t.Fatalf("waiting = %v", q.waiting)
	}
	got := q.take()
	if len(got) != 2 || got[0] != a || got[1] != c {
		t.Fatalf("batch = %v", got)
	}
	if q.withdraw(a) {
		t.Fatal("a call a flusher has was withdrawn")
	}
	if len(q.waiting) != 0 {
		t.Fatalf("waiting = %v", q.waiting)
	}
}
