// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

// While OnError does not return, the database fails and works again a
// thousand times and handlers get stuck and return: the errors that wait
// for OnError stay few, at most 2 of the database and 2 for each worker.
// Once OnError returns, it gets each failure that began with its end, in
// order, and the last of each says how things stand now.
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
	c := &consumer{q: &Queue{name: "jobs"}, cfg: consumeConfig{workers: workers}, notes: newNotifier(f)}
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	// Freed first, so that end does not wait for ever on a failure.
	defer c.notes.end()
	defer free()
	c.failed(errors.New("fail 0"), takeStmt)
	recv(t, first, "OnError gets the first failure")
	most := 0
	stuck := map[int64]bool{}
	for i := 1; i <= 1000; i++ {
		c.worked(takeStmt)
		c.failed(fmt.Errorf("fail %d", i), takeStmt)
		// Up to workers handlers stuck at once, each returning later.
		id := int64(i)
		c.mu.Lock()
		c.notes.add(&StuckError{Queue: "jobs", ID: id, Attempt: 1, run: holdKey{id, 1}})
		stuck[id] = true
		if old := id - workers + 1; old > 0 {
			c.notes.add(&StuckError{Queue: "jobs", ID: old, Attempt: 1, Returned: true, run: holdKey{old, 1}})
			delete(stuck, old)
		}
		c.mu.Unlock()
		most = max(most, c.notes.waiting())
	}
	if limit := 2 + 2*workers; most > limit {
		t.Fatalf("up to %d errors waited for OnError, want %d at most", most, limit)
	}
	free()
	eventually(t, 5*time.Second, "OnError gets what waits", func() bool { return c.notes.waiting() == 0 })
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	var db []*DatabaseError
	stuckSeen := map[int64][]bool{}
	for _, err := range got {
		var d *DatabaseError
		var s *StuckError
		switch {
		case errors.As(err, &d):
			db = append(db, d)
		case errors.As(err, &s):
			stuckSeen[s.ID] = append(stuckSeen[s.ID], s.Returned)
		default:
			t.Fatalf("OnError got %v", err)
		}
	}
	// The database: began and recovered in turn, each recovered with the
	// Since of the began before it, and failing at the end, as it is.
	for i, d := range db {
		if d.Recovered != (i%2 == 1) || d.Recovered && !d.Since.Equal(db[i-1].Since) {
			t.Fatalf("database error %d of %d: %v (recovered %v), want began and recovered in turn", i, len(db), d, d.Recovered)
		}
	}
	if len(db) == 0 || db[len(db)-1].Recovered {
		t.Fatalf("%d database errors, the last recovered: want it failing, as it is", len(db))
	}
	if last := db[len(db)-1].Err.Error(); len(db) > 1 && last == "fail 0" {
		t.Fatalf("the last failure given: %q, want a later one", last)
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
	})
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

// Folding keeps the order in which things happened across the errors of
// the database and of handlers stuck: a failure that ended, began again
// and ended again while f did not return reaches f as one failure that
// ended at the last end, after a handler stuck in between.
func TestFoldKeepsOrder(t *testing.T) {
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
	})
	defer n.end()
	a := time.Now()
	b, c := a.Add(time.Second), a.Add(2*time.Second)
	n.add(&DatabaseError{Queue: "jobs", Since: a, Tries: 1})
	recv(t, started, "f gets the failure")
	n.add(&DatabaseError{Queue: "jobs", Since: a, Tries: 1, Recovered: true, at: b})
	n.add(&DatabaseError{Queue: "jobs", Since: b, Tries: 1})
	n.add(&StuckError{Queue: "jobs", ID: 7, Started: b, run: holdKey{7, 1}})
	n.add(&DatabaseError{Queue: "jobs", Since: b, Tries: 1, Recovered: true, at: c})
	close(release)
	var got []string
	for range 3 {
		switch e := recv(t, out, "f gets the next").(type) {
		case *DatabaseError:
			if e.Recovered {
				got = append(got, fmt.Sprintf("failure from %v recovered at %v", e.Since.Sub(a), e.at.Sub(a)))
			} else {
				got = append(got, fmt.Sprintf("failure from %v", e.Since.Sub(a)))
			}
		case *StuckError:
			got = append(got, fmt.Sprintf("stuck %d", e.ID))
		}
	}
	want := []string{"failure from 0s", "stuck 7", "failure from 0s recovered at 2s"}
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
		notes: newNotifier(func(err error) { out <- err }),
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
