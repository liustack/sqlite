// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package watcher

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// A Stop that dies between dropping the triggers and deleting the changes
// leaves the table stopping: List shows it, Run returns ErrStopped, and
// New of the table first deletes the old changes, which no handler gets.
func TestStopCrash(t *testing.T) {
	db, _ := openDB(t)
	w := newWatcher(t, db, "orders")
	mustExec(t, db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1500) INSERT INTO orders (id) SELECT i FROM n`)
	ctx, cancel := context.WithCancel(t.Context())
	stopHook = cancel // dies before the first batch
	defer func() { stopHook = nil }()
	if err := Stop(ctx, db, "orders"); err == nil {
		t.Fatal("Stop with its ctx ended returned nil")
	}
	stopHook = nil
	if n := pending(t, db, "orders"); n != 1500 {
		t.Fatalf("%d changes", n)
	}
	l, err := List(t.Context(), db)
	if err != nil || len(l) != 1 || !l[0].Stopping || l[0].Waiting != 1500 {
		t.Fatalf("List: %+v, %v", l, err)
	}
	if err := w.Run(t.Context(), func(context.Context, *Change) error { return nil }); !errors.Is(err, ErrStopped) {
		t.Fatalf("Run of a table stopping: %v", err)
	}
	w = newWatcher(t, db, "orders")
	if n := pending(t, db, "orders"); n != 0 {
		t.Fatalf("New left %d changes of before the Stop", n)
	}
	mustExec(t, db, `INSERT INTO orders (id) VALUES (5000)`)
	r := start(t, w, nil)
	if got := ids(t, r.wait(t, 1)); !slices.Equal(got, []int64{5000}) {
		t.Fatalf("changes of rows %v", got)
	}
	if l, err := List(t.Context(), db); err != nil || len(l) != 1 || l[0].Stopping {
		t.Fatalf("List: %+v, %v", l, err)
	}
}

// Stop, then New in another process, both between two checks of a Run:
// the Run still returns ErrStopped, as its table was stopped.
func TestStopThenNew(t *testing.T) {
	old := checkEvery
	checkEvery = 500 * time.Millisecond
	defer func() { checkEvery = old }()
	db, path := openDB(t)
	w := newWatcher(t, db, "orders")
	r := start(t, w, nil)
	time.Sleep(50 * time.Millisecond)
	other := openPath(t, path)
	if err := Stop(t.Context(), other, "orders"); err != nil {
		t.Fatal(err)
	}
	newWatcher(t, other, "orders")
	if err := r.returned(t); !errors.Is(err, ErrStopped) {
		t.Fatalf("Run: %v, want ErrStopped", err)
	}
}
