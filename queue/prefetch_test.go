// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// heldBodies gives the bodies of the messages held, by id.
func heldBodies(t *testing.T, q *Queue) []string {
	t.Helper()
	return column(t, q.db, `SELECT CAST(body AS TEXT) FROM `+defaultTable+` WHERE state = ? ORDER BY id`, stateTaken)
}

// With Prefetch, Consume holds up to Prefetch messages more than its
// workers run, the oldest, taken ahead with one statement, and starts them
// as workers come free. No more handlers than workers run at once.
func TestPrefetchHolds(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	for i := range 10 {
		publish(t, q, fmt.Sprint(i))
	}
	var running, most atomic.Int32
	release := make(chan struct{})
	consume(t, q, func(ctx context.Context, m *Message) error {
		n := running.Add(1)
		defer running.Add(-1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		<-release
		return nil
	}, Workers(2), Prefetch(3))
	eventually(t, 5*time.Second, "two handlers run", func() bool { return running.Load() == 2 })
	time.Sleep(200 * time.Millisecond)
	if got := heldBodies(t, q); !slices.Equal(got, []string{"0", "1", "2", "3", "4"}) {
		t.Fatalf("held with two workers busy and Prefetch(3): %q, want the oldest 5", got)
	}
	if n := count(t, db, `SELECT count(DISTINCT token) FROM `+defaultTable+` WHERE state = ?`, stateTaken); n != 1 {
		t.Fatalf("the 5 messages were taken by %d takes, want 1", n)
	}
	close(release)
	eventually(t, 5*time.Second, "the table is empty", func() bool { return count(t, db, `SELECT count(*) FROM `+defaultTable) == 0 })
	if most.Load() != 2 {
		t.Fatalf("%d handlers ran at once, want 2", most.Load())
	}
}

// The messages taken ahead start in the order they came due, after those
// taken for the free workers. With one worker, the handlers run in that
// order. (With more, two handlers that start at once run in the order Go
// gives them.)
func TestPrefetchOrder(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	var want []string
	for i := range 20 {
		publish(t, q, fmt.Sprint(i))
		want = append(want, fmt.Sprint(i))
	}
	var mu sync.Mutex
	var order []string
	consume(t, q, func(ctx context.Context, m *Message) error {
		mu.Lock()
		order = append(order, string(m.Body))
		mu.Unlock()
		return nil
	}, Workers(1), Prefetch(3))
	eventually(t, 5*time.Second, "the table is empty", func() bool { return count(t, db, `SELECT count(*) FROM `+defaultTable) == 0 })
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(order, want) {
		t.Fatalf("handled in the order %q, want %q", order, want)
	}
}

// The order is that of when the messages came due, not of their IDs: one
// published with a delay comes after those that came due before it, with
// Prefetch as without.
func TestPrefetchOrderDue(t *testing.T) {
	for _, p := range []int{0, 3} {
		t.Run(fmt.Sprint("prefetch=", p), func(t *testing.T) {
			db := openDB(t)
			q := newQueue(t, db, "jobs")
			publish(t, q, "late1", Delay(400*time.Millisecond))
			publish(t, q, "late2", Delay(200*time.Millisecond))
			publish(t, q, "early1")
			publish(t, q, "early2")
			eventually(t, 5*time.Second, "all four due", func() bool {
				return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE run_at <= ?`, time.Now().UnixMilli()) == 4
			})
			order := make(chan string, 4)
			consume(t, q, func(ctx context.Context, m *Message) error {
				order <- string(m.Body)
				return nil
			}, Workers(1), Prefetch(p))
			var got []string
			for range 4 {
				got = append(got, recv(t, order, "a message is handled"))
			}
			if want := []string{"early1", "early2", "late2", "late1"}; !slices.Equal(got, want) {
				t.Fatalf("handled %q, want %q, the order they came due", got, want)
			}
		})
	}
}

// With Prefetch, a worker goes on to its next message while the result of
// its last one is written, and the messages taken ahead and those whose
// result is not yet written count together: once they are Prefetch, a
// worker waits for its write. When ctx ends, Consume returns only once
// those results are written.
func TestPrefetchResults(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	for _, b := range []string{"a", "b", "c", "d"} {
		publish(t, q, b)
	}
	started := make(chan string, 4)
	var returned sync.Map
	goA := make(chan struct{})
	r := consume(t, q, func(ctx context.Context, m *Message) error {
		started <- string(m.Body)
		if string(m.Body) == "a" {
			<-goA
		}
		returned.Store(string(m.Body), true)
		return nil
	}, Workers(1), Prefetch(2), timed(func(t *timing) { t.shutdown = 5 * time.Second }))
	if b := recv(t, started, "a starts"); b != "a" {
		t.Fatalf("%s started first, want a", b)
	}
	if got := heldBodies(t, q); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("held: %q, want a, b and c", got)
	}
	// No result can be written while the transaction holds the write lock.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS counts (n INTEGER)`); err != nil {
		t.Fatal(err)
	}
	close(goA)
	for _, want := range []string{"b", "c"} {
		if b := recv(t, started, want+" starts while the results before it are not written"); b != want {
			t.Fatalf("%s started, want %s", b, want)
		}
	}
	eventually(t, 5*time.Second, "c returns", func() bool { _, ok := returned.Load("c"); return ok })
	select {
	case b := <-started:
		t.Fatalf("%s started with the results of a and b not written, want the worker to wait for that of c", b)
	case <-time.After(300 * time.Millisecond):
	}
	r.cancel()
	select {
	case <-r.ended:
		t.Fatal("Consume returned with three results not written")
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := r.wait(t, 5*time.Second); err != nil {
		t.Fatalf("Consume: %v", err)
	}
	left := rowsOf(t, db, defaultTable, "1")
	if len(left) != 1 || string(left[0].body) != "d" || left[0].state != stateWaiting || left[0].attempt != 0 {
		t.Fatalf("left in the table once Consume returned: %+v, want only d, never taken", left)
	}
}

// When ctx ends, the messages taken ahead go back at once, the take not
// counted, as do those of the handlers that stop.
func TestPrefetchShutdown(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	for i := range 6 {
		publish(t, q, fmt.Sprint(i))
	}
	started := make(chan struct{}, 6)
	r := consume(t, q, func(ctx context.Context, m *Message) error {
		started <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}, Workers(1), Prefetch(3), timed(func(t *timing) { t.shutdown, t.cancelled = 100*time.Millisecond, time.Second }))
	recv(t, started, "a handler runs")
	eventually(t, 5*time.Second, "4 messages held", func() bool { return len(heldBodies(t, q)) == 4 })
	stop := time.Now()
	if err := r.stop(t, 5*time.Second); err != nil {
		t.Fatalf("Consume: %v", err)
	}
	if took := time.Since(stop); took > 500*time.Millisecond {
		t.Fatalf("Consume returned %v after its context ended, want 100ms", took)
	}
	for _, row := range rowsOf(t, db, defaultTable, "1") {
		if row.state != stateWaiting || row.attempt != 0 || time.UnixMilli(row.runAt).After(time.Now()) {
			t.Fatalf("after shutdown: %+v, want each message waiting now, never taken", row)
		}
	}
	if len(started) != 0 {
		t.Fatalf("%d more handlers started, want only one", len(started))
	}
}

// The holds of the messages taken ahead are renewed as those of the
// messages handled: another Consume does not take them, also past the
// length of a hold.
func TestPrefetchRenew(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	for _, b := range []string{"a", "b", "c"} {
		publish(t, q, b)
	}
	short := timed(func(t *timing) { t.lease, t.renew = 500*time.Millisecond, 100*time.Millisecond })
	type call struct {
		who, body string
		attempt   int
	}
	calls := make(chan call, 6)
	started := make(chan struct{}, 1)
	consume(t, q, func(ctx context.Context, m *Message) error {
		calls <- call{"first", string(m.Body), m.Attempt}
		if string(m.Body) == "a" {
			started <- struct{}{}
			time.Sleep(1500 * time.Millisecond)
		}
		return nil
	}, Workers(1), Prefetch(2), short)
	recv(t, started, "a runs")
	if got := heldBodies(t, q); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("held: %q, want a, b and c", got)
	}
	consume(t, q, func(ctx context.Context, m *Message) error {
		calls <- call{"second", string(m.Body), m.Attempt}
		return nil
	}, short)
	var got []call
	for range 3 {
		got = append(got, recv(t, calls, "a message is handled"))
	}
	want := []call{{"first", "a", 1}, {"first", "b", 1}, {"first", "c", 1}}
	if !slices.Equal(got, want) {
		t.Fatalf("handled %+v, want %+v", got, want)
	}
	select {
	case c := <-calls:
		t.Fatalf("handled %+v too", c)
	case <-time.After(200 * time.Millisecond):
	}
}

// A message taken ahead whose hold cannot be renewed goes back before the
// hold ends, the take not counted, as the handler that runs has its
// context cancelled.
func TestPrefetchHoldNotRenewed(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	for _, b := range []string{"a", "b", "c"} {
		publish(t, q, b)
	}
	type call struct {
		body    string
		attempt int
		cause   error
	}
	calls := make(chan call, 6)
	started := make(chan struct{}, 1)
	consume(t, q, func(ctx context.Context, m *Message) error {
		if string(m.Body) == "a" {
			started <- struct{}{}
			<-ctx.Done()
		}
		calls <- call{string(m.Body), m.Attempt, context.Cause(ctx)}
		return ctx.Err()
	}, Workers(1), Prefetch(2), shortHold, timed(func(t *timing) { t.backoff = func(int) time.Duration { return time.Hour } }))
	recv(t, started, "a runs")
	if got := heldBodies(t, q); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("held: %q, want a, b and c", got)
	}
	refuseRenewals(t)
	got := map[string]call{}
	for range 3 {
		c := recv(t, calls, "a message is handled")
		got[c.body] = c
	}
	if !errors.Is(got["a"].cause, errHoldNotRenewed) {
		t.Fatalf("the handler of a: %+v, want its context ended with %v", got["a"], errHoldNotRenewed)
	}
	// Given back and taken again, not dropped: once a hold ends, its take
	// counts.
	if got["b"].attempt != 1 || got["c"].attempt != 1 {
		t.Fatalf("b and c: %+v, %+v, want each at attempt 1", got["b"], got["c"])
	}
}

// The messages taken ahead hold at most 16 MiB of bodies: with bodies of
// the longest length, 1 MiB, a worker that runs and Prefetch(100) hold 17.
// Each worker that is free still gets a message.
func TestPrefetchBytes(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	body := strings.Repeat("x", maxBody)
	for range 20 {
		publish(t, q, body)
	}
	release := make(chan struct{})
	var handled atomic.Int32
	consume(t, q, func(ctx context.Context, m *Message) error {
		<-release
		handled.Add(1)
		return nil
	}, Workers(1), Prefetch(100))
	eventually(t, 10*time.Second, "17 messages held", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = ?`, stateTaken) == 17
	})
	time.Sleep(300 * time.Millisecond)
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = ?`, stateTaken); n != 17 {
		t.Fatalf("%d messages of 1 MiB held, want 17: one handled and 16 MiB ahead", n)
	}
	close(release)
	eventually(t, 10*time.Second, "the table is empty", func() bool { return count(t, db, `SELECT count(*) FROM `+defaultTable) == 0 })
	if handled.Load() != 20 {
		t.Fatalf("%d handled, want 20", handled.Load())
	}
}

// A dead message taken ahead by a Consume with Dead and deleted while it
// waits for a worker is not handed out: the renewal that finds it gone
// forgets it.
func TestPrefetchDeleted(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "orders")
	now := time.Now()
	insertDead(t, db, "orders", "", now.Add(-time.Second), "a", "")
	b := insertDead(t, db, "orders", "", now, "b", "")
	started := make(chan string, 2)
	release := make(chan struct{})
	consume(t, q, func(ctx context.Context, m *Message) error {
		started <- string(m.Body)
		if string(m.Body) == "a" {
			<-release
		}
		return nil
	}, Dead(), Workers(1), Prefetch(1), shortHold)
	if got := recv(t, started, "a runs"); got != "a" {
		t.Fatalf("%s runs, want a", got)
	}
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = ?`, stateDeadHeld); n != 2 {
		t.Fatalf("%d dead messages held, want a and b", n)
	}
	if n, err := q.Delete(t.Context(), b); err != nil || n != 1 {
		t.Fatalf("deleted %d: %v, want 1", n, err)
	}
	time.Sleep(300 * time.Millisecond) // a renewal
	close(release)
	select {
	case got := <-started:
		t.Fatalf("%s handed out once deleted", got)
	case <-time.After(300 * time.Millisecond):
	}
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable); n != 0 {
		t.Fatalf("%d rows left, want none", n)
	}
}
