// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/liustack/sqlite/queue"
)

// subStats gives the stats of the subscription sub of q.
func subStats(t *testing.T, q *queue.Queue, sub string) queue.SubStats {
	t.Helper()
	stats, err := q.Stats(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range stats {
		if s.Sub == sub {
			return s
		}
	}
	t.Fatalf("stats %+v have no subscription %q", stats, sub)
	return queue.SubStats{}
}

// deadInBoth gives a queue with subscriptions a and b and one message that
// is dead in both, and its ID.
func deadInBoth(t *testing.T) (*queue.Queue, int64) {
	t.Helper()
	db := openApp(t)
	q := newApp(t, db, "jobs", queue.Subscriptions("a", "b"))
	if err := q.Publish(t.Context(), []byte("x")); err != nil {
		t.Fatal(err)
	}
	fail := func(context.Context, *queue.Message) error { return queue.NoRetry(errors.New("bounced")) }
	for _, sub := range []string{"a", "b"} {
		consumeUntil(t, q, fail, "dead in "+sub, func() bool { return subStats(t, q, sub).Dead == 1 }, queue.Sub(sub))
	}
	dead, err := q.Dead(t.Context(), 10, queue.Sub("a"))
	if err != nil || len(dead) != 1 {
		t.Fatalf("dead of a: %v, %v", dead, err)
	}
	return q, dead[0].ID
}

// Requeue and Delete act in the subscription they are given, though the
// message has the same ID in every subscription.
func TestRequeueOneSubscription(t *testing.T) {
	q, id := deadInBoth(t)
	if n, err := q.Requeue(t.Context(), []int64{id}, queue.Sub("a")); err != nil || n != 1 {
		t.Fatalf("Requeue changed %d, want 1: %v", n, err)
	}
	if a, b := subStats(t, q, "a"), subStats(t, q, "b"); a.Waiting != 1 || a.Dead != 0 || b.Dead != 1 || b.Waiting != 0 {
		t.Fatalf("a %+v, b %+v: want a waiting, b still dead", a, b)
	}
}

func TestDeleteOneSubscription(t *testing.T) {
	q, id := deadInBoth(t)
	if n, err := q.Delete(t.Context(), []int64{id}, queue.Sub("a")); err != nil || n != 1 {
		t.Fatalf("Delete changed %d, want 1: %v", n, err)
	}
	if a, b := subStats(t, q, "a"), subStats(t, q, "b"); a.Dead != 0 || b.Dead != 1 {
		t.Fatalf("a %+v, b %+v: want a empty, b still dead", a, b)
	}
	if dead, err := q.Dead(t.Context(), 10, queue.Sub("b")); err != nil || len(dead) != 1 || dead[0].ID != id {
		t.Fatalf("dead of b: %v, %v", dead, err)
	}
}

// With named subscriptions, Requeue and Delete need Sub, and a Sub the queue
// does not have is an error. Nothing changes.
func TestDeadNeedsSub(t *testing.T) {
	q, id := deadInBoth(t)
	ops := map[string]func(...queue.DeadOption) (int, error){
		"Requeue": func(o ...queue.DeadOption) (int, error) { return q.Requeue(t.Context(), []int64{id}, o...) },
		"Delete":  func(o ...queue.DeadOption) (int, error) { return q.Delete(t.Context(), []int64{id}, o...) },
	}
	for name, op := range ops {
		if n, err := op(); err == nil || n != 0 || !strings.Contains(err.Error(), "a, b") {
			t.Errorf("%s with no Sub: %d, %v, want an error naming a, b", name, n, err)
		}
		if n, err := op(queue.Sub("c")); err == nil || n != 0 || !strings.Contains(err.Error(), `no subscription "c"`) {
			t.Errorf("%s with Sub c: %d, %v, want an error for c", name, n, err)
		}
	}
	for _, sub := range []string{"a", "b"} {
		if s := subStats(t, q, sub); s.Dead != 1 || s.Waiting != 0 {
			t.Errorf("%s %+v, want it unchanged", sub, s)
		}
	}
}

// A queue with only the default subscription needs no Sub.
func TestDeadDefaultSubscription(t *testing.T) {
	db := openApp(t)
	q := newApp(t, db, "jobs")
	for range 2 {
		if err := q.Publish(t.Context(), []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	kill(t, q, 2)
	dead, err := q.Dead(t.Context(), 10)
	if err != nil || len(dead) != 2 {
		t.Fatalf("dead: %v, %v", dead, err)
	}
	if n, err := q.Requeue(t.Context(), []int64{dead[0].ID}); err != nil || n != 1 {
		t.Fatalf("Requeue changed %d, want 1: %v", n, err)
	}
	if n, err := q.Delete(t.Context(), []int64{dead[1].ID}); err != nil || n != 1 {
		t.Fatalf("Delete changed %d, want 1: %v", n, err)
	}
	if s := statsOf(t, q); s.Waiting != 1 || s.Dead != 0 {
		t.Fatalf("stats %+v, want one waiting", s)
	}
}
