// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"errors"
	"testing"
	"time"
)

// Extend moves the time limit: the message is not taken again at the old
// one, and is at the new one.
func TestExtend(t *testing.T) {
	db := openDB(t)
	ctx := t.Context()
	q := newQueue(t, db, "jobs", Timeout(100*time.Millisecond))
	push(t, q, db, "x")
	m := pop(t, q)
	old := m.Deadline
	if err := m.Extend(ctx, hour); err != nil {
		t.Fatal(err)
	}
	if d := time.Until(m.Deadline); d < 59*time.Minute || d > hour+time.Second || !m.Deadline.After(old) {
		t.Fatalf("Deadline is %v from now, was %v", d, old)
	}
	noPop(t, q, 300*time.Millisecond) // past the first limit

	// A shorter limit counts from now too.
	if err := m.Extend(ctx, 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	again := pop(t, q) // waits for the new limit
	if again.ID != m.ID || again.Attempt != 2 {
		t.Fatalf("taken again: %+v", again)
	}
	before, _ := rowOf(t, db, DefaultTable, m.ID)
	if err := m.Extend(ctx, hour); !errors.Is(err, ErrExpired) {
		t.Fatalf("Extend of a message taken again: %v, want ErrExpired", err)
	}
	if after, _ := rowOf(t, db, DefaultTable, m.ID); after.state != before.state || after.attempt != before.attempt || after.token != before.token {
		t.Fatalf("the row changed: %+v, was %+v", after, before)
	}
	if run := count(t, db, `SELECT run_at FROM `+DefaultTable+` WHERE id = ?`, m.ID); time.UnixMilli(int64(run)).After(time.Now().Add(time.Minute)) {
		t.Fatal("the refused Extend moved the time limit")
	}

	if err := again.Ack(ctx); err != nil {
		t.Fatal(err)
	}
	if err := again.Extend(ctx, hour); !errors.Is(err, ErrExpired) {
		t.Fatalf("Extend after Ack: %v, want ErrExpired", err)
	}
}

// An Extend that comes past the time limit counts while no other Pop has
// taken the message, as a late Ack does.
func TestExtendLate(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs", Timeout(30*time.Millisecond))
	push(t, q, db, "x")
	m := pop(t, q)
	time.Sleep(40 * time.Millisecond)
	if err := m.Extend(t.Context(), hour); err != nil {
		t.Fatalf("Extend past the time limit, not taken again: %v", err)
	}
	noPop(t, q, 100*time.Millisecond)
}

// The last attempt of a message is not made dead at its first time limit
// once it is extended.
func TestExtendLastAttempt(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs", Timeout(50*time.Millisecond), MaxAttempts(1))
	push(t, q, db, "x")
	m := pop(t, q)
	if err := m.Extend(t.Context(), hour); err != nil {
		t.Fatal(err)
	}
	noPop(t, q, 150*time.Millisecond)
	if r, ok := rowOf(t, db, DefaultTable, m.ID); !ok || r.state != stateTaken {
		t.Fatalf("the row: %+v, %v", r, ok)
	}
	if err := m.Ack(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// A time limit that is not in the future is refused, and changes nothing.
func TestExtendNotLonger(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	push(t, q, db, "x")
	m := pop(t, q)
	was := m.Deadline
	for _, d := range []time.Duration{0, -time.Second} {
		if err := m.Extend(t.Context(), d); err == nil || errors.Is(err, ErrExpired) {
			t.Fatalf("Extend(%v): %v", d, err)
		}
	}
	if !m.Deadline.Equal(was) {
		t.Fatalf("Deadline moved to %v", m.Deadline)
	}
	if err := m.Ack(t.Context()); err != nil {
		t.Fatal(err)
	}
}
