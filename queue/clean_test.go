// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

// limited sets the limits of a queue for a test.
func limited(f func(*limits)) Option { return func(c *config) { f(&c.lim) } }

// put adds a row to the table: a message of a subscription in a state,
// with a key unless key is "". A dead one died at runAt.
func put(t *testing.T, db *sql.DB, queue, sub string, state int, runAt time.Time, key string) int64 {
	t.Helper()
	var k, deadAt any
	if key != "" {
		k = key
	}
	if state == stateDead {
		deadAt = ms(runAt)
	}
	res, err := db.Exec(`INSERT INTO `+defaultTable+` (queue, sub, state, attempt, run_at, token, body, published_at, dedup_key, error, dead_at)
		VALUES (?, ?, ?, 1, ?, 7, x'2a', ?, ?, 'failed', ?)`,
		queue, sub, state, ms(runAt), ms(runAt.Add(-time.Hour)), k, deadAt)
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// clean runs a round of cleanup of q.
func clean(t *testing.T, q *Queue) {
	t.Helper()
	if err := q.clean(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// gone fails the test unless the rows of ids are deleted.
func gone(t *testing.T, db *sql.DB, ids ...int64) {
	t.Helper()
	for _, id := range ids {
		if rs := rowsOf(t, db, defaultTable, "id = ?", id); len(rs) != 0 {
			t.Errorf("message %d is still there: %+v", id, rs[0])
		}
	}
}

// kept fails the test unless the rows of ids are what is left of messages
// with a key: no body, no error, kept until about when.
func kept(t *testing.T, db *sql.DB, when time.Time, ids ...int64) {
	t.Helper()
	for _, id := range ids {
		r := rowOf(t, db, id)
		if r.state != stateDone || len(r.body) != 0 || r.err.Valid ||
			r.runAt < ms(when.Add(-time.Second)) || r.runAt > ms(when.Add(time.Second)) {
			t.Errorf("message %d: %+v, want it kept for its key until %v", id, r, when)
		}
		if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE id = ? AND dead_at IS NULL`, id); n != 1 {
			t.Errorf("message %d is still dead", id)
		}
	}
}

// in fails the test unless the row of id is in state.
func in(t *testing.T, db *sql.DB, state int, ids ...int64) {
	t.Helper()
	for _, id := range ids {
		if r := rowOf(t, db, id); r.state != state {
			t.Errorf("message %d in state %d, want %d", id, r.state, state)
		}
	}
}

// A message handled and kept for its key is deleted once the key is no
// longer kept.
func TestCleanKeys(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	now := time.Now()
	ended := put(t, db, "jobs", "", stateDone, now.Add(-time.Millisecond), "a")
	keeps := put(t, db, "jobs", "", stateDone, now.Add(time.Hour), "b")
	other := put(t, db, "other", "", stateDone, now.Add(-time.Hour), "c")
	clean(t, q)
	gone(t, db, ended)
	in(t, db, stateDone, keeps, other)
}

// A dead message is deleted 30 days after it died. One with a key keeps it
// for 24 hours more.
func TestCleanDead(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	now := time.Now()
	month := 30 * 24 * time.Hour
	old := put(t, db, "jobs", "", stateDead, now.Add(-month-time.Minute), "")
	oldKeyed := put(t, db, "jobs", "", stateDead, now.Add(-month-time.Minute), "k")
	young := put(t, db, "jobs", "", stateDead, now.Add(-month+time.Hour), "")
	clean(t, q)
	gone(t, db, old)
	kept(t, db, now.Add(24*time.Hour), oldKeyed)
	in(t, db, stateDead, young)
	publish(t, q, "again", Dedup("k"))
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE dedup_key = 'k'`); n != 1 {
		t.Fatalf("%d rows with the key, want it kept", n)
	}
}

// A subscription keeps its newest dead messages up to the limit, in
// batches.
func TestCleanDeadLimit(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs", limited(func(l *limits) { l.maxDead, l.batch = 5, 2 }))
	now := time.Now()
	var ids []int64
	for i := range 9 {
		key := ""
		if i == 1 {
			key = "k"
		}
		ids = append(ids, put(t, db, "jobs", "", stateDead, now.Add(time.Duration(i-10)*time.Minute), key))
	}
	other := put(t, db, "other", "", stateDead, now.Add(-time.Hour), "")
	clean(t, q)
	gone(t, db, ids[0], ids[2], ids[3])
	kept(t, db, now.Add(24*time.Hour), ids[1])
	in(t, db, stateDead, ids[4:]...)
	in(t, db, stateDead, other)
}

// A message that came due and is not taken for 7 days is dead, with why in
// its error: also one held whose hold ended.
func TestCleanStale(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	now := time.Now()
	week := 7 * 24 * time.Hour
	stale := put(t, db, "jobs", "", stateWaiting, now.Add(-week-time.Minute), "")
	ended := put(t, db, "jobs", "", stateTaken, now.Add(-week-time.Minute), "")
	fresh := put(t, db, "jobs", "", stateWaiting, now.Add(-week+time.Hour), "")
	held := put(t, db, "jobs", "", stateTaken, now.Add(time.Minute), "")
	clean(t, q)
	in(t, db, stateDead, stale, ended)
	in(t, db, stateWaiting, fresh)
	in(t, db, stateTaken, held)
	for _, id := range []int64{stale, ended} {
		r := rowOf(t, db, id)
		if !strings.Contains(r.err.String, "7 days") || r.runAt < ms(now) {
			t.Errorf("message %d: %+v, want it dead now with why", id, r)
		}
		if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE id = ? AND dead_at >= ?`, id, ms(now)); n != 1 {
			t.Errorf("message %d did not die now", id)
		}
	}
}

// Each rule goes on in batches until nothing is left to change.
func TestCleanBatches(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs", limited(func(l *limits) { l.batch = 2 }))
	now := time.Now()
	var stale, ended []int64
	for range 5 {
		stale = append(stale, put(t, db, "jobs", "", stateWaiting, now.Add(-8*24*time.Hour), ""))
		ended = append(ended, put(t, db, "jobs", "", stateDone, now.Add(-time.Minute), fmt.Sprint(len(ended))))
	}
	clean(t, q)
	in(t, db, stateDead, stale...)
	gone(t, db, ended...)
}

// The messages of a subscription no longer declared are deleted, as
// Unsubscribe does: those with a key are kept for it.
func TestCleanUndeclared(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "orders", Subscriptions("a"))
	now := time.Now()
	var plain, keyed []int64
	for i, state := range []int{stateWaiting, stateTaken, stateDead} {
		plain = append(plain, put(t, db, "orders", "gone", state, now, ""))
		keyed = append(keyed, put(t, db, "orders", "gone", state, now, fmt.Sprint(i)))
	}
	a := put(t, db, "orders", "a", stateWaiting, now, "")
	def := put(t, db, "orders", "", stateDead, now, "")
	other := put(t, db, "other", "gone", stateWaiting, now, "")
	clean(t, q)
	gone(t, db, plain...)
	kept(t, db, now.Add(24*time.Hour), keyed...)
	in(t, db, stateWaiting, a, other)
	in(t, db, stateDead, def)
}
