// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Stats counts the messages of each subscription by how they stand, and
// says how long the one that came due first has waited.
func TestStats(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	now := time.Now()
	insert(t, db, "jobs", stateWaiting, 0, now.Add(-time.Minute), "due a minute ago")
	insert(t, db, "jobs", stateWaiting, 2, now, "due again after a failure")
	insert(t, db, "jobs", stateTaken, 1, now.Add(-2*time.Minute), "its hold ended two minutes ago")
	insert(t, db, "jobs", stateWaiting, 0, now.Add(time.Hour), "delayed")
	insert(t, db, "jobs", stateTaken, 1, now.Add(time.Minute), "held")
	insert(t, db, "jobs", stateDone, 1, now.Add(time.Hour), "handled, kept for its key")
	insertDead(t, db, "jobs", "", now, "dead", "")
	insertDead(t, db, "jobs", "", now, "dead too", "")
	insert(t, db, "other", stateWaiting, 0, now.Add(-time.Hour), "of another queue")

	st, err := q.Stats(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(st) != 1 {
		t.Fatalf("%+v, want the default subscription", st)
	}
	s := st[0]
	waited := time.Since(now) + 2*time.Minute
	if s.Sub != "" || s.Waiting != 3 || s.Delayed != 1 || s.Held != 1 || s.Dead != 2 ||
		s.OldestWait < 2*time.Minute || s.OldestWait > waited+time.Millisecond {
		t.Fatalf("%+v, want 3 waiting, 1 delayed, 1 held, 2 dead, the oldest waiting 2 minutes", s)
	}

	o := newQueue(t, db, "orders", Subscriptions("b", "a"))
	insert(t, db, "orders", stateWaiting, 0, now.Add(time.Hour), "not for a subscription")
	publish(t, o, "x")
	st, err = o.Stats(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%+v", st); len(st) != 2 || st[0].Sub != "a" || st[1].Sub != "b" || st[0].Waiting != 1 || st[1].Waiting != 1 {
		t.Fatalf("%s, want a and b with a message each", got)
	}
}

// Stats tells how the messages stand at the time it reads them, not at the
// time it began to wait for a connection: a message due as it was
// published is not delayed.
func TestStatsWaited(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	q.cl.wait()
	db.SetMaxOpenConns(1)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	got := make(chan []SubStats, 1)
	go func() {
		st, err := q.Stats(t.Context())
		if err != nil {
			t.Error(err)
		}
		got <- st
	}()
	eventually(t, 5*time.Second, "Stats waits for a connection", func() bool { return db.Stats().WaitCount > 0 })
	time.Sleep(10 * time.Millisecond)
	if err := q.PublishTx(t.Context(), tx, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if st := recv(t, got, "Stats ends"); len(st) != 1 || st[0].Waiting != 1 || st[0].Delayed != 0 || st[0].OldestWait < 0 {
		t.Fatalf("%+v, want the message waiting", st)
	}
}

// Stats reads all the subscriptions at one time: a message published goes
// to each in one write, so each has as many waiting while no Consume runs.
func TestStatsAtOnce(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "orders", Subscriptions("a", "b"))
	stop, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := q.Publish(context.Background(), []byte("x")); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	defer func() {
		close(stop)
		<-ended
	}()
	end := time.Now().Add(time.Second)
	for time.Now().Before(end) {
		st, err := q.Stats(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(st) != 2 || st[0].Waiting != st[1].Waiting {
			t.Fatalf("%+v, want a and b with as many waiting", st)
		}
	}
}
