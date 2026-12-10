// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package cdc

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/liustack/sqlite/queue"
)

// An Unwatch that dies between dropping the triggers and deleting the
// changes leaves the table stopping: List shows it, Consume returns
// ErrStopped, and Watch of the table first deletes the old changes, which
// no handler gets.
func TestUnwatchCrash(t *testing.T) {
	db, _ := openDB(t)
	q := watch(t, db, "orders")
	mustExec(t, db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1500) INSERT INTO orders (id) SELECT i FROM n`)
	ctx, cancel := context.WithCancel(t.Context())
	stopHook = cancel // dies before the first batch
	defer func() { stopHook = nil }()
	if err := Unwatch(ctx, db, "orders"); err == nil {
		t.Fatal("Unwatch with its ctx ended returned nil")
	}
	stopHook = nil
	if n := kept(t, db, "orders"); n != 1500 {
		t.Fatalf("%d changes", n)
	}
	l, err := List(t.Context(), db)
	if err != nil || len(l) != 1 || !l[0].Stopping {
		t.Fatalf("List: %+v, %v", l, err)
	}
	s, err := q.Subscription(t.Context(), "s")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Consume(t.Context(), func(context.Context, *queue.Message) error { return nil }); !errors.Is(err, queue.ErrStopped) {
		t.Fatalf("Consume of a table stopping: %v", err)
	}
	q = watch(t, db, "orders")
	if n := kept(t, db, "orders"); n != 0 {
		t.Fatalf("Watch left %d changes of before the Unwatch", n)
	}
	mustExec(t, db, `INSERT INTO orders (id) VALUES (5000)`)
	r := start(t, q, nil)
	if got := ids(t, r.wait(t, 1)); !slices.Equal(got, []int64{5000}) {
		t.Fatalf("changes of rows %v", got)
	}
	if l, err := List(t.Context(), db); err != nil || len(l) != 1 || l[0].Stopping {
		t.Fatalf("List: %+v, %v", l, err)
	}
}

// Unwatch, then Watch in another process, both between two checks of a
// Consume: the Consume still returns ErrStopped, as its table was
// unwatched, also when a subscription of the same name is made again.
func TestUnwatchThenWatch(t *testing.T) {
	old := checkEvery
	checkEvery = 500 * time.Millisecond
	defer func() { checkEvery = old }()
	db, path := openDB(t)
	q := watch(t, db, "orders")
	r := start(t, q, nil)
	time.Sleep(50 * time.Millisecond)
	other := openPath(t, path)
	if err := Unwatch(t.Context(), other, "orders"); err != nil {
		t.Fatal(err)
	}
	watch(t, other, "orders")
	if err := r.returned(t); !errors.Is(err, queue.ErrStopped) {
		t.Fatalf("Consume: %v, want ErrStopped", err)
	}
}
