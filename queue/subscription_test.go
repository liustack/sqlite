// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// subs gives the names of the subscriptions Stats lists for q.
func subs(t *testing.T, q *Queue) []string {
	t.Helper()
	var out []string
	for name := range statsOf(t, q) {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// Subscribe with a name the queue has opens the subscription it has: two
// handles of one name share its messages, each handled once.
func TestSubscribeTwice(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "orders")
	a, err := q.Subscribe(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	again, err := q.Subscribe(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if got := subs(t, q); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("subscriptions %v, want [a]", got)
	}
	publish(t, q, "one")
	got := make(chan string, 2)
	h := func(ctx context.Context, m *Message) error {
		got <- string(m.Body)
		return nil
	}
	consume(t, a, h)
	consume(t, again, h)
	if b := recv(t, got, "the message"); b != "one" {
		t.Fatalf("got %q", b)
	}
	eventually(t, 5*time.Second, "the message is handled", func() bool { return empty(t, q) })
	select {
	case b := <-got:
		t.Fatalf("%q handled twice", b)
	case <-time.After(100 * time.Millisecond):
	}
}

// Two processes that Subscribe at once make one subscription, which gets
// each message of the default subscription once, handed over a few at a
// time by both.
func TestSubscribeAtOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	dbs := []*sql.DB{openPath(t, path), openPath(t, path)}
	q := newQueue(t, dbs[0], "orders")
	const n = 200
	for i := range n {
		publish(t, q, strconv.Itoa(i))
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(dbs))
	for _, db := range dbs {
		wg.Go(func() {
			p, err := New(t.Context(), db, "orders", limited(func(l *limits) { l.batch = 7 }))
			if err == nil {
				_, err = p.Subscribe(t.Context(), "a")
			}
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := subs(t, q); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("subscriptions %v, want [a]", got)
	}
	if s := statsOf(t, q)["a"]; s.Waiting != n {
		t.Fatalf("a has %+v, want %d waiting", s, n)
	}
}

// Subscription opens only a subscription the queue has: with another name
// it fails, and writes nothing, so it does not wait for the write lock.
func TestSubscriptionUnknown(t *testing.T) {
	db := openDB(t, "_pragma=busy_timeout(50)")
	q := newQueue(t, db, "orders")
	if _, err := q.Subscribe(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	holdLock(t, db, time.Second)
	if _, err := q.Subscription(t.Context(), "a"); err != nil {
		t.Fatalf("Subscription of a subscription the queue has, while the write lock is held: %v", err)
	}
	_, err := q.Subscription(t.Context(), "typo")
	if err == nil || !strings.Contains(err.Error(), `"typo"`) || !strings.Contains(err.Error(), "Subscribe") {
		t.Fatalf("Subscription of a subscription the queue does not have: %v", err)
	}
	if got := subs(t, q); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("subscriptions %v, want [a]", got)
	}
	for _, name := range []string{""} {
		if _, err := q.Subscription(t.Context(), name); err == nil {
			t.Errorf("Subscription(%q): no error", name)
		}
		if _, err := q.Subscribe(t.Context(), name); err == nil {
			t.Errorf("Subscribe(%q): no error", name)
		}
	}
}

// The first named subscription takes the messages of the default one that
// are not handled yet, and from then on the methods of the Queue on the
// default subscription fail, pointing to Subscribe: also in another
// process, which reads it from the database.
func TestSubscribeTakesOver(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	db := openPath(t, path)
	other := newQueue(t, openPath(t, path), "orders")
	q := newQueue(t, db, "orders")
	for _, b := range []string{"one", "two", "three"} {
		publish(t, q, b)
	}
	a, err := q.Subscribe(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if got := subs(t, q); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("subscriptions %v, want [a]", got)
	}
	got := make(chan *Message, 3)
	consume(t, a, func(ctx context.Context, m *Message) error {
		got <- m
		return nil
	})
	var bs []string
	for range 3 {
		m := recv(t, got, "a message of a")
		if m.Sub != "a" {
			t.Errorf("message %q has Sub %q, want a", m.Body, m.Sub)
		}
		bs = append(bs, string(m.Body))
	}
	slices.Sort(bs)
	if !slices.Equal(bs, []string{"one", "three", "two"}) {
		t.Fatalf("a got %v", bs)
	}
	h := func(context.Context, *Message) error { return nil }
	for _, p := range []*Queue{q, other} {
		calls := map[string]error{
			"Consume":     p.Consume(t.Context(), h),
			"ConsumeDead": p.ConsumeDead(t.Context(), h),
		}
		_, calls["Dead"] = p.Dead(t.Context(), 10)
		_, calls["Requeue"] = p.Requeue(t.Context(), []int64{1})
		_, calls["Delete"] = p.Delete(t.Context(), []int64{1})
		for name, err := range calls {
			if err == nil || !strings.Contains(err.Error(), "Subscribe") {
				t.Errorf("%s of the default subscription of a queue with a named one: %v", name, err)
			}
		}
	}
}

// A queue without a default subscription, as those of package watcher will
// be, refuses the methods of the default subscription.
func TestNoDefault(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "orders")
	if _, err := db.Exec(`UPDATE ` + defaultTable + `_queues SET no_default = 1 WHERE queue = 'orders'`); err != nil {
		t.Fatal(err)
	}
	h := func(context.Context, *Message) error { return nil }
	if err := q.Consume(t.Context(), h); err == nil || !strings.Contains(err.Error(), "Subscribe") {
		t.Fatalf("Consume of a queue with no default subscription: %v", err)
	}
	if _, err := q.Dead(t.Context(), 1); err == nil || !strings.Contains(err.Error(), "Subscribe") {
		t.Fatalf("Dead of a queue with no default subscription: %v", err)
	}
	if _, err := q.Subscribe(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
}

// Message.Sub is the name of the subscription the message is handed out
// for or listed in: "" for the default one.
func TestMessageSub(t *testing.T) {
	db := openDB(t)
	def := newQueue(t, db, "plain")
	publish(t, def, "x")
	got := make(chan *Message, 1)
	consume(t, def, func(ctx context.Context, m *Message) error {
		got <- m
		return nil
	})
	if m := recv(t, got, "a message of the default subscription"); m.Sub != "" {
		t.Errorf("a message of the default subscription has Sub %q", m.Sub)
	}

	q := newQueue(t, db, "orders")
	a, err := q.Subscribe(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	publish(t, q, "dies")
	died := make(chan *Message, 1)
	consume(t, a, func(ctx context.Context, m *Message) error {
		died <- m
		return NoRetry(errors.New("no"))
	})
	if m := recv(t, died, "the live message"); m.Sub != "a" {
		t.Errorf("Consume: Sub %q, want a", m.Sub)
	}
	var dead []Message
	eventually(t, 5*time.Second, "the message is dead", func() bool {
		dead, err = a.Dead(t.Context(), 10)
		if err != nil {
			t.Fatal(err)
		}
		return len(dead) == 1
	})
	if dead[0].Sub != "a" || dead[0].Error == "" || dead[0].DeadAt.IsZero() {
		t.Errorf("Dead: %+v, want Sub a, an Error and DeadAt", dead[0])
	}
	deadGot := make(chan *Message, 1)
	consumeDead(t, a, func(ctx context.Context, m *Message) error {
		deadGot <- m
		return nil
	})
	if m := recv(t, deadGot, "the dead message"); m.Sub != "a" || m.DeadAt.IsZero() {
		t.Errorf("ConsumeDead: Sub %q, DeadAt %v", m.Sub, m.DeadAt)
	}
}

// A Subscription whose subscription was removed through another handle
// fails, also once a subscription of the same name is made again: only
// Subscribe makes one, and the handle does not follow it.
func TestSubscriptionRemoved(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "orders")
	a, err := q.Subscribe(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := q.Subscribe(t.Context(), "b")
	if err != nil {
		t.Fatal(err)
	}
	publish(t, q, "x")
	other, err := q.Subscription(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Unsubscribe(t.Context()); err != nil {
		t.Fatal(err)
	}
	h := func(context.Context, *Message) error { return nil }
	fails := func(when string) {
		t.Helper()
		calls := map[string]error{
			"Consume":     a.Consume(t.Context(), h),
			"ConsumeDead": a.ConsumeDead(t.Context(), h),
		}
		_, calls["Dead"] = a.Dead(t.Context(), 10)
		_, calls["Requeue"] = a.Requeue(t.Context(), []int64{1})
		_, calls["Delete"] = a.Delete(t.Context(), []int64{1})
		for name, err := range calls {
			if err == nil || !strings.Contains(err.Error(), "Unsubscribe") {
				t.Errorf("%s %s: %v", name, when, err)
			}
		}
	}
	fails("after another handle removed the subscription")
	if got := subs(t, q); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("subscriptions %v, want [b]: a handle made a again", got)
	}
	if _, err := q.Subscribe(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	fails("once the subscription was made again")
	// Unsubscribe of a handle whose subscription is gone leaves the new one.
	if err := a.Unsubscribe(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := subs(t, q); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("subscriptions %v, want [a b]", got)
	}
	if s := statsOf(t, q)["b"]; s.Waiting != 1 {
		t.Fatalf("b has %+v, want its message", s)
	}
	_ = b
}
