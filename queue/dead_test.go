// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// insertDead adds a dead message to the table, as Consume leaves one: taken
// 20 times, with its last error, published an hour before it died.
func insertDead(t *testing.T, db *sql.DB, queue, sub string, deadAt time.Time, body, key string) int64 {
	t.Helper()
	d := delivery{queue: queue, sub: sub, state: stateDead, attempt: 20, runAt: ms(deadAt), publishedAt: ms(deadAt.Add(-time.Hour)),
		token: 7, body: []byte(body), err: "failed", deadAt: ms(deadAt)}
	if key != "" {
		d.key = key
	}
	return add(t, db, d)
}

// idsOf gives the IDs of dead messages.
func idsOf(ms []DeadMessage) []int64 {
	var out []int64
	for _, m := range ms {
		out = append(out, m.ID)
	}
	return out
}

// Dead lists the dead messages of a subscription by ID, a page at a time,
// with what a program needs to decide what to do with them.
func TestDead(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	now := time.Now()
	var ids []int64
	for i := range 5 {
		ids = append(ids, insertDead(t, db, "jobs", "", now.Add(time.Duration(-i)*time.Minute), fmt.Sprint(i), ""))
	}
	insertDead(t, db, "other", "", now, "of another queue", "")
	insert(t, db, "jobs", stateWaiting, 0, now, "waiting")

	page, err := q.Dead(t.Context(), 3)
	if err != nil {
		t.Fatal(err)
	}
	if got := idsOf(page); fmt.Sprint(got) != fmt.Sprint(ids[:3]) {
		t.Fatalf("first page %v, want %v", got, ids[:3])
	}
	m := page[1]
	deadAt := time.UnixMilli(ms(now.Add(-time.Minute)))
	if string(m.Body) != "1" || m.Attempt != 20 || m.Error != "failed" || !m.DeadAt.Equal(deadAt) || !m.PublishedAt.Equal(deadAt.Add(-time.Hour)) {
		t.Fatalf("listed %+v", m)
	}
	page, err = q.Dead(t.Context(), 3, After(page[2].ID))
	if err != nil {
		t.Fatal(err)
	}
	if got := idsOf(page); fmt.Sprint(got) != fmt.Sprint(ids[3:]) {
		t.Fatalf("second page %v, want %v", got, ids[3:])
	}
	if page, err := q.Dead(t.Context(), 3, After(ids[4])); err != nil || len(page) != 0 {
		t.Fatalf("after the last: %v, %v", idsOf(page), err)
	}
	for _, n := range []int{0, -1} {
		if _, err := q.Dead(t.Context(), n); err == nil {
			t.Errorf("Dead(%d): no error", n)
		}
	}
}

// The dead messages of a named subscription are listed with Sub, as
// Consume takes them.
func TestDeadSub(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "orders", Subscriptions("a", "b"))
	a := insertDead(t, db, "orders", "a", time.Now(), "x", "")
	insertDead(t, db, "orders", "b", time.Now(), "x", "")
	if _, err := q.Dead(t.Context(), 10); err == nil || !strings.Contains(err.Error(), "Sub") {
		t.Fatalf("Dead with no Sub of a queue with named subscriptions: %v", err)
	}
	if _, err := q.Dead(t.Context(), 10, Sub("c")); err == nil || !strings.Contains(err.Error(), `"c"`) {
		t.Fatalf("Dead of a subscription not declared: %v", err)
	}
	page, err := q.Dead(t.Context(), 10, Sub("a"))
	if err != nil || fmt.Sprint(idsOf(page)) != fmt.Sprint([]int64{a}) {
		t.Fatalf("dead of a: %v, %v", idsOf(page), err)
	}
}

// Requeue gives a dead message back to its subscription with its attempts
// from 0, and wakes a Consume that waits. What is not a dead message of the
// queue is left alone.
// A time past its bound is explained by the disk or a stall (trials).
func TestRequeue(t *testing.T) {
	trials(t, func(t *testing.T, tr *trial) {
		db := openDB(t)
		tr.watch(t, db)
		q := newQueue(t, db, "jobs")
		now := time.Now()
		a := insertDead(t, db, "jobs", "", now, "a", "")
		b := insertDead(t, db, "jobs", "", now, "b", "")
		other := insertDead(t, db, "other", "", now, "of another queue", "")
		got := make(chan Message, 1)
		consume(t, q, func(ctx context.Context, m *Message) error {
			got <- *m
			return nil
		}, timed(func(t *timing) { t.poll = time.Hour }))
		time.Sleep(50 * time.Millisecond) // Consume waits
		start := time.Now()
		if n, err := q.Requeue(t.Context(), []int64{a, other, 1 << 40}); err != nil || n != 1 {
			t.Fatalf("changed %d, want 1: %v", n, err)
		}
		m := recv(t, got, "the message requeued is handled")
		if m.ID != a || m.Attempt != 1 || string(m.Body) != "a" {
			t.Fatalf("handled %+v, want message %d on attempt 1", m, a)
		}
		tr.late("handled after Requeue", start, time.Now(), 0, time.Second)
		for id, state := range map[int64]int{b: stateDead, other: stateDead} {
			if r := rowOf(t, db, id); r.state != state {
				t.Errorf("message %d in state %d, want %d", id, r.state, state)
			}
		}
		if n, err := q.Requeue(t.Context(), nil); err != nil || n != 0 {
			t.Fatalf("changed %d, want 0: %v", n, err)
		}
	})
}

// Requeue leaves out a dead message that a handler of dead messages holds,
// so that a handler of live messages does not run it at the same time.
func TestRequeueHeld(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	id := insertDead(t, db, "jobs", "", time.Now(), "dead", "")
	started, end := make(chan struct{}), make(chan struct{})
	free := sync.OnceFunc(func() { close(end) })
	consume(t, q, func(context.Context, *Message) error {
		close(started)
		<-end
		return nil
	}, Dead())
	t.Cleanup(free) // before Consume is stopped
	recv(t, started, "the handler of dead messages runs")
	if n, err := q.Requeue(t.Context(), []int64{id}); err != nil || n != 0 {
		t.Fatalf("changed %d, want 0: %v", n, err)
	}
	if r := rowOf(t, db, id); r.state != stateDeadHeld {
		t.Fatalf("the message held for the handler of dead messages: %+v, want it still held", r)
	}
	free()
	eventually(t, 5*time.Second, "the handler of dead messages handles it", func() bool {
		return count(t, db, `SELECT count(*) FROM `+view(defaultTable)+` WHERE id = ?`, id) == 0
	})
}

// A dead message whose hold ended, as when the process of its handler died,
// is no longer held: Requeue gives it back.
func TestRequeueHoldEnded(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	id := insertDead(t, db, "jobs", "", time.Now(), "dead", "")
	holdDead(t, db, id, 1, time.Now().Add(-time.Second))
	before := time.Now()
	if n, err := q.Requeue(t.Context(), []int64{id}); err != nil || n != 1 {
		t.Fatalf("changed %d, want 1: %v", n, err)
	}
	if r := deadRowOf(t, db, id); r.state != stateWaiting || r.deadAttempt != 0 || r.deadAt.Valid || r.runAt < ms(before) {
		t.Fatalf("requeued: %+v, want it waiting from now", r)
	}
}

// Delete deletes dead messages. One with a key keeps it for 24 hours, as a
// message handled does, so that publishing it again does nothing.
func TestDelete(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	now := time.Now()
	plain := insertDead(t, db, "jobs", "", now, "plain", "")
	keyed := insertDead(t, db, "jobs", "", now, "keyed", "k")
	other := insertDead(t, db, "other", "", now, "of another queue", "")
	waiting := insert(t, db, "jobs", stateWaiting, 0, now, "waiting")
	start := time.Now()
	if n, err := q.Delete(t.Context(), []int64{plain, keyed, other, waiting}); err != nil || n != 2 {
		t.Fatalf("changed %d, want 2: %v", n, err)
	}
	if n := count(t, db, `SELECT count(*) FROM `+view(defaultTable)+` WHERE id = ?`, plain); n != 0 {
		t.Fatal("the message with no key is still there")
	}
	gone(t, db, plain, keyed)
	if at, ok := freedAt(t, db, "jobs", "k"); !ok || at < ms(start) || at > ms(time.Now()) {
		t.Fatalf("the key freed at %d (%v), want it kept from Delete on", at, ok)
	}
	publish(t, q, "again", Dedup("k"))
	if n := count(t, db, `SELECT count(*) FROM `+view(defaultTable)+` WHERE dedup_key = 'k'`); n != 0 {
		t.Fatalf("%d messages with the key, want the key kept", n)
	}
	if rowOf(t, db, other).state != stateDead || rowOf(t, db, waiting).state != stateWaiting {
		t.Fatal("Delete changed what is not a dead message of the queue")
	}
}
