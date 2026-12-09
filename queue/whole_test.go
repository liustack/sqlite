// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"
)

// whole checks the rows of the queues of defaultTable: every delivery has
// its message, and every message has a delivery, as no queue keeps a
// message that no subscription has.
func whole(t *testing.T, db *sql.DB, after string) {
	t.Helper()
	if n := count(t, db, `SELECT count(*) FROM `+deliveries+` AS d
		WHERE NOT EXISTS (SELECT 1 FROM main.`+defaultTable+` WHERE id = d.msg)`); n != 0 {
		t.Errorf("after %s: %d deliveries without their message", after, n)
	}
	if n := count(t, db, `SELECT count(*) FROM main.`+defaultTable+` AS m
		WHERE NOT EXISTS (SELECT 1 FROM `+deliveries+` WHERE msg = m.id)`); n != 0 {
		t.Errorf("after %s: %d messages that no subscription has", after, n)
	}
}

// Each way a delivery or a message goes leaves no delivery without its
// message and no message without a delivery: a result, a dead message
// deleted or handled, Unsubscribe, the hand-over to the first named
// subscriptions, cleanup, and a DELETE of the program on either table.
func TestNoDanglingRows(t *testing.T) {
	db := openDB(t)
	lim := limited(func(l *limits) { l.maxDead = 3 })
	q := newQueue(t, db, "jobs", lim)
	ctx := t.Context()
	pub := func(prefix string, n int) {
		for i := range n {
			var opts []PublishOption
			if i%2 == 0 {
				opts = append(opts, Dedup(fmt.Sprint(prefix, i)))
			}
			publish(t, q, fmt.Sprint(prefix, i), opts...)
		}
	}
	// run consumes sub with h until cond holds.
	run := func(sub string, h func(context.Context, *Message) error, cond func(SubStats) bool, opts ...ConsumeOption) {
		t.Helper()
		r := consume(t, q, h, append(opts, Sub(sub))...)
		eventually(t, 10*time.Second, sub+" is through", func() bool { return cond(statsOf(t, q)[sub]) })
		r.cancel()
		if err := r.wait(t, 10*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	nothing := func(s SubStats) bool { return s.Waiting+s.Delayed+s.Held+s.Dead == 0 }
	steps := []struct {
		name string
		do   func()
	}{
		{"Publish to the default subscription", func() {
			pub("d", 20)
			dead, err := q.Dead(ctx, 1)
			if err != nil || len(dead) != 0 {
				t.Fatalf("dead %v %v", dead, err)
			}
		}},
		{"the hand-over to the first named subscriptions", func() {
			q = newQueue(t, db, "jobs", Subscriptions("a", "b", "c", "d"), lim)
		}},
		{"Publish to named subscriptions", func() { pub("n", 20) }},
		{"the results of a", func() {
			run("a", func(context.Context, *Message) error { return nil }, nothing)
		}},
		{"the deaths in b", func() {
			run("b", func(context.Context, *Message) error { return NoRetry(errors.New("no")) },
				func(s SubStats) bool { return s.Waiting+s.Delayed+s.Held == 0 })
		}},
		{"Delete", func() {
			dead, err := q.Dead(ctx, 3, Sub("b"))
			if err != nil || len(dead) == 0 {
				t.Fatalf("dead %v %v", dead, err)
			}
			if _, err := q.Delete(ctx, ids(dead), Sub("b")); err != nil {
				t.Fatal(err)
			}
		}},
		{"the handler of dead messages of b", func() {
			run("b", func(context.Context, *Message) error { return nil }, nothing, Dead())
		}},
		{"Unsubscribe", func() {
			if err := q.Unsubscribe(ctx, "c"); err != nil {
				t.Fatal(err)
			}
		}},
		{"a DELETE of messages by the program", func() {
			if _, err := db.Exec(`DELETE FROM main.` + defaultTable + ` WHERE id % 3 = 0`); err != nil {
				t.Fatal(err)
			}
		}},
		{"a DELETE of deliveries by the program", func() {
			if _, err := db.Exec(`DELETE FROM ` + deliveries + ` WHERE msg % 2 = 0`); err != nil {
				t.Fatal(err)
			}
		}},
		{"cleanup", func() {
			// Dead in d long ago, and more dead in d than it keeps.
			old := time.Now().Add(-31 * 24 * time.Hour)
			for i := range 6 {
				insertDead(t, db, "jobs", "d", old.Add(time.Duration(i)*48*time.Hour), fmt.Sprint("dead", i), "")
			}
			whole(t, db, "the rows the test added")
			if err := q.clean(ctx); err != nil {
				t.Fatal(err)
			}
			if s := statsOf(t, q)["d"]; s.Dead != 3 {
				t.Fatalf("d keeps %d dead, want 3", s.Dead)
			}
		}},
		{"Unsubscribe of a subscription not declared", func() {
			// What a write from outside the queue leaves.
			add(t, db, delivery{queue: "jobs", sub: "e", runAt: ms(time.Now()), publishedAt: ms(time.Now()), body: []byte("e")})
			whole(t, db, "the delivery the test added")
			if err := q.Unsubscribe(ctx, "e"); err != nil {
				t.Fatal(err)
			}
		}},
		{"the results of d", func() {
			run("d", func(context.Context, *Message) error { return nil },
				func(s SubStats) bool { return s.Waiting+s.Delayed+s.Held == 0 })
			run("d", func(context.Context, *Message) error { return nil }, nothing, Dead())
		}},
	}
	for _, s := range steps {
		s.do()
		whole(t, db, s.name)
	}
	// Each subscription handled or deleted what it had, and so the messages
	// are gone.
	for sub, s := range statsOf(t, q) {
		if !nothing(s) {
			t.Errorf("%s has %+v at the end", sub, s)
		}
	}
	if n := count(t, db, `SELECT count(*) FROM main.`+defaultTable); n != 0 {
		t.Errorf("%d messages at the end", n)
	}
}
