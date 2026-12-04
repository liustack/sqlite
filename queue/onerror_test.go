// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testClock is the clock of a notifier in a test, set by the test.
type testClock struct{ ns atomic.Int64 }

func (c *testClock) now() time.Time  { return time.Unix(0, c.ns.Load()) }
func (c *testClock) set(t time.Time) { c.ns.Store(t.UnixNano()) }

// clockOf gives n a clock that the test sets, at t.
func clockOf(n *notifier, t time.Time) *testClock {
	c := &testClock{}
	c.set(t)
	n.mu.Lock()
	n.now = c.now
	n.mu.Unlock()
	return c
}

// dbErr is a *DatabaseError of kind k with the error msg.
func dbErr(k stmtKind, msg string) *DatabaseError {
	return &DatabaseError{Queue: "jobs", Op: k.String(), Err: errors.New(msg), kind: k}
}

// Of each kind of statement, OnError gets at most one *DatabaseError each
// errorEvery: the first at once, also the first after a quiet time, and
// the next one it gets carries how many of its kind it did not get. Each
// kind counts on its own.
func TestDatabaseErrorsLimited(t *testing.T) {
	out := make(chan error, 8)
	n := newNotifier(func(err error) { out <- err }, errorEvery)
	defer n.end()
	t0 := time.Now()
	clk := clockOf(n, t0)
	var got []string
	told := func() {
		t.Helper()
		e := recv(t, out, "OnError gets the error").(*DatabaseError)
		got = append(got, fmt.Sprintf("%s %v skipped %d", e.Op, e.Err, e.Skipped))
	}
	clk.set(t0)
	n.database(dbErr(takeStmt, "t0"))
	told()
	clk.set(t0.Add(time.Second))
	n.database(dbErr(takeStmt, "t1"))
	clk.set(t0.Add(time.Second))
	n.database(dbErr(renewStmt, "r1"))
	told()
	clk.set(t0.Add(2 * time.Second))
	n.database(dbErr(takeStmt, "t2"))
	clk.set(t0.Add(errorEvery - time.Millisecond))
	n.database(dbErr(takeStmt, "t3"))
	clk.set(t0.Add(errorEvery))
	n.database(dbErr(takeStmt, "t4"))
	told()
	// Quiet for a minute: the next comes at once, with none skipped.
	clk.set(t0.Add(time.Minute))
	n.database(dbErr(takeStmt, "t5"))
	told()
	clk.set(t0.Add(time.Minute))
	n.database(dbErr(renewStmt, "r2"))
	told()
	if len(out) != 0 {
		t.Fatalf("OnError got %v more", <-out)
	}
	want := []string{"take t0 skipped 0", "renew r1 skipped 0", "take t4 skipped 3", "take t5 skipped 0", "renew r2 skipped 0"}
	if !slices.Equal(got, want) {
		t.Fatalf("OnError got %q, want %q", got, want)
	}
	e := dbErr(takeStmt, "disk is full")
	e.Skipped = 3
	if s := e.Error(); !strings.Contains(s, "take failed") || !strings.Contains(s, "disk is full") || !strings.Contains(s, "3 more take errors before it") {
		t.Fatalf("the text %q does not say what failed, and how many more", s)
	}
}

// The limit counts from when OnError got the last *DatabaseError of a kind,
// not from when it was queued: while OnError is busy, one that waits
// reaches it late, and the next of its kind comes only errorEvery after.
// Skipped counts those that failed after the one before and before this
// one.
func TestDatabaseErrorsLimitedFromDelivery(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	out := make(chan error, 8)
	first := true
	n := newNotifier(func(err error) {
		if first {
			first = false
			close(started)
			<-release
			return
		}
		out <- err
	}, errorEvery)
	defer n.end()
	t0 := time.Now()
	clk := clockOf(n, t0)
	// OnError is busy with a handler stuck.
	n.add(&StuckError{Queue: "jobs", ID: 1, Started: t0, run: holdKey{1, 1}})
	recv(t, started, "OnError gets the handler stuck")
	n.database(dbErr(takeStmt, "e1"))
	clk.set(t0.Add(time.Second))
	n.database(dbErr(takeStmt, "e2"))
	// OnError gets e1 10 seconds after it was queued.
	clk.set(t0.Add(10 * time.Second))
	close(release)
	if e := recv(t, out, "OnError gets e1").(*DatabaseError); e.Err.Error() != "e1" || e.Skipped != 0 {
		t.Fatalf("OnError got %v, skipped %d, want e1, none skipped", e, e.Skipped)
	}
	clk.set(t0.Add(10*time.Second + 12*time.Millisecond))
	n.database(dbErr(takeStmt, "e3"))
	select {
	case e := <-out:
		t.Fatalf("OnError got %v 12ms after the one before", e)
	case <-time.After(100 * time.Millisecond):
	}
	clk.set(t0.Add(10*time.Second + errorEvery))
	n.database(dbErr(takeStmt, "e4"))
	if e := recv(t, out, "OnError gets e4").(*DatabaseError); e.Err.Error() != "e4" || e.Skipped != 2 {
		t.Fatalf("OnError got %v, skipped %d, want e4 with e2 and e3 skipped", e, e.Skipped)
	}
}

// While OnError does not return, each kind of statement fails a thousand
// times, each past errorEvery after the last, and handlers get stuck and
// return: the errors that wait for OnError stay few, at most one of each
// kind and 2 for each worker. Once OnError returns, it gets them in the
// order they came, and no failure is lost from the counts: each told
// counts itself and those skipped before it.
func TestOnErrorWaitingBounded(t *testing.T) {
	const workers = 3
	release := make(chan struct{})
	var mu sync.Mutex
	var got []error
	first := make(chan struct{})
	f := func(err error) {
		mu.Lock()
		got = append(got, err)
		n := len(got)
		mu.Unlock()
		if n == 1 {
			close(first)
			<-release
		}
	}
	n := newNotifier(f, errorEvery)
	clk := clockOf(n, time.Now())
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	// Freed first, so that end does not wait for ever on f.
	defer n.end()
	defer free()
	t0 := time.Now()
	clk.set(t0)
	n.database(dbErr(takeStmt, "0"))
	recv(t, first, "OnError gets the first failure")
	added := map[stmtKind]int{takeStmt: 1}
	most := 0
	stuck := map[int64]bool{}
	for i := 1; i <= 1000; i++ {
		clk.set(t0.Add(time.Duration(i) * errorEvery))
		for k := range numKinds {
			n.database(dbErr(k, strconv.Itoa(i)))
			added[k]++
		}
		// Up to workers handlers stuck at once, each returning later.
		id := int64(i)
		n.add(&StuckError{Queue: "jobs", ID: id, Attempt: 1, run: holdKey{id, 1}})
		stuck[id] = true
		if old := id - workers + 1; old > 0 {
			n.add(&StuckError{Queue: "jobs", ID: old, Attempt: 1, Returned: true, run: holdKey{old, 1}})
			delete(stuck, old)
		}
		most = max(most, n.waiting())
	}
	if limit := int(numKinds) + 2*workers; most > limit {
		t.Fatalf("up to %d errors waited for OnError, want %d at most", most, limit)
	}
	free()
	eventually(t, 5*time.Second, "OnError gets what waits", func() bool { return n.waiting() == 0 })
	// One more of each kind, long after, carries what was skipped since.
	clk.set(t0.Add(24 * time.Hour))
	for k := range numKinds {
		n.database(dbErr(k, "last"))
		added[k]++
	}
	eventually(t, 5*time.Second, "OnError gets the last of each kind", func() bool {
		mu.Lock()
		defer mu.Unlock()
		last := 0
		for _, err := range got {
			if d, ok := err.(*DatabaseError); ok && d.Err.Error() == "last" {
				last++
			}
		}
		return last == int(numKinds)
	})
	mu.Lock()
	defer mu.Unlock()
	counted := map[string]int{}
	// The number in the error of each kind grows: "0", then 1 to 1000,
	// then "last".
	lastAt := map[string]int{}
	for k := range numKinds {
		lastAt[k.String()] = -1
	}
	stuckSeen := map[int64][]bool{}
	for _, err := range got {
		var d *DatabaseError
		var s *StuckError
		switch {
		case errors.As(err, &d):
			counted[d.Op] += 1 + d.Skipped
			i, _ := strconv.Atoi(d.Err.Error())
			if d.Err.Error() == "last" {
				i = 1 << 30
			}
			if i <= lastAt[d.Op] {
				t.Fatalf("%s: error %v came after %d, want them in order", d.Op, d.Err, lastAt[d.Op])
			}
			lastAt[d.Op] = i
		case errors.As(err, &s):
			stuckSeen[s.ID] = append(stuckSeen[s.ID], s.Returned)
		default:
			t.Fatalf("OnError got %v", err)
		}
	}
	for k, want := range added {
		if counted[k.String()] != want {
			t.Fatalf("%s: OnError counted %d failures, told and skipped, want %d", k, counted[k.String()], want)
		}
	}
	// Each handler: stuck, then returned, never returned alone, and stuck
	// at the end for those stuck now.
	for id, seen := range stuckSeen {
		if len(seen) > 2 || seen[0] || len(seen) == 2 && !seen[1] {
			t.Fatalf("handler %d: returned %v in order, want stuck and then returned", id, seen)
		}
		if now := len(seen) == 1; now != stuck[id] {
			t.Fatalf("handler %d: given as stuck %v at the end, stuck now %v", id, now, stuck[id])
		}
	}
	for id := range stuck {
		if len(stuckSeen[id]) != 1 {
			t.Fatalf("handler %d is stuck now, OnError got %v", id, stuckSeen[id])
		}
	}
}

// The end of a handler stuck pairs with the start of its own run, not with
// that of another run of the same message and attempt, as after Requeue:
// while f does not return, a run that returns drops only its own start.
func TestStuckPairsByRun(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	out := make(chan error, 8)
	first := true
	n := newNotifier(func(err error) {
		out <- err
		if first {
			first = false
			close(started)
			<-release
		}
	}, errorEvery)
	defer n.end()
	t0 := time.Now()
	a := &StuckError{Queue: "jobs", ID: 1, Attempt: 1, Started: t0, run: holdKey{1, 10}}
	b := &StuckError{Queue: "jobs", ID: 1, Attempt: 1, Started: t0.Add(time.Second), run: holdKey{1, 20}}
	n.add(a)
	recv(t, started, "f gets the first run stuck")
	n.add(b)
	ended := *a
	ended.Returned = true
	n.add(&ended)
	close(release)
	var got []string
	for range 3 {
		s := recv(t, out, "f gets the next").(*StuckError)
		got = append(got, fmt.Sprintf("token %d returned %v", s.run.token, s.Returned))
	}
	if want := []string{"token 10 returned false", "token 20 returned false", "token 10 returned true"}; !slices.Equal(got, want) {
		t.Fatalf("f got %q, want %q", got, want)
	}
}

// While OnError does not return, the errors of the database and of
// handlers stuck that wait reach it in the order they came.
func TestOnErrorInOrder(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	out := make(chan error, 8)
	first := true
	n := newNotifier(func(err error) {
		out <- err
		if first {
			first = false
			close(started)
			<-release
		}
	}, errorEvery)
	defer n.end()
	t0 := time.Now()
	n.database(dbErr(takeStmt, "a"))
	recv(t, started, "f gets the first")
	n.add(&StuckError{Queue: "jobs", ID: 7, Started: t0, run: holdKey{7, 1}})
	n.database(dbErr(renewStmt, "b"))
	n.add(&StuckError{Queue: "jobs", ID: 8, Started: t0, run: holdKey{8, 1}})
	n.database(dbErr(resultStmt, "c"))
	close(release)
	var got []string
	for range 5 {
		switch e := recv(t, out, "f gets the next").(type) {
		case *DatabaseError:
			got = append(got, e.Op+" "+e.Err.Error())
		case *StuckError:
			got = append(got, fmt.Sprintf("stuck %d", e.ID))
		}
	}
	want := []string{"take a", "stuck 7", "renew b", "stuck 8", "result c"}
	if !slices.Equal(got, want) {
		t.Fatalf("f got %q, want %q", got, want)
	}
}

// Handlers found stuck by one look reach OnError in the order their time
// ran out, the oldest first, whatever the order of the map that holds them.
func TestStuckInOrder(t *testing.T) {
	const n = 8
	out := make(chan error, n)
	c := &consumer{
		q:     &Queue{name: "jobs"},
		cfg:   consumeConfig{workers: n, maxRun: time.Minute, t: timing{stuck: time.Second, poll: time.Second}},
		held:  map[holdKey]*job{},
		notes: newNotifier(func(err error) { out <- err }, errorEvery),
	}
	defer c.notes.end()
	t0 := time.Now().Add(-time.Hour)
	for i := range n {
		// The IDs go the other way from the starts.
		j := &job{m: Message{ID: int64(n - i), Attempt: 1}, token: int64(i + 1), start: t0.Add(time.Duration(i) * time.Second), worker: true}
		c.held[j.key()] = j
	}
	c.findStuck(true)
	var got []int64
	for range n {
		got = append(got, recv(t, out, "OnError gets the next handler stuck").(*StuckError).ID)
	}
	if want := []int64{8, 7, 6, 5, 4, 3, 2, 1}; !slices.Equal(got, want) {
		t.Fatalf("OnError got the handlers stuck %v, want %v, the oldest start first", got, want)
	}
}
