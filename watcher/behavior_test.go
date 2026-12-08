// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package watcher

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A handler that fails gets its change again, with the next attempt and the
// error of the one before. RetryIn hands it out again after its wait, the
// attempt not counted.
func TestRetry(t *testing.T) {
	db, _ := openDB(t)
	w := newWatcher(t, db, "orders")
	mustExec(t, db, `INSERT INTO orders (id) VALUES (1), (2)`)
	var waited atomic.Bool
	r := start(t, w, func(ctx context.Context, c *Change) error {
		id := values(t, c.New)["id"].(int64)
		switch {
		case id == 1 && c.Attempt == 1:
			return errors.New("try again")
		case id == 2 && !waited.Swap(true):
			return RetryIn(50 * time.Millisecond)
		}
		return nil
	})
	got := r.wait(t, 2)
	if got[0].Attempt != 2 || got[0].Error != "try again" {
		t.Errorf("change of row 1: attempt %d, error %q", got[0].Attempt, got[0].Error)
	}
	if got[1].Attempt != 1 || got[1].Error != "" {
		t.Errorf("change of row 2 after RetryIn: attempt %d, error %q", got[1].Attempt, got[1].Error)
	}
}

// The options of Run are checked as it starts.
func TestRunOptions(t *testing.T) {
	db, _ := openDB(t)
	w := newWatcher(t, db, "orders")
	h := func(context.Context, *Change) error { return nil }
	for _, opt := range []RunOption{Workers(0), MaxAttempts(0), MaxRun(0)} {
		if err := w.Run(t.Context(), h, opt); err == nil || strings.Contains(err.Error(), "context") {
			t.Errorf("Run with a bad option: %v", err)
		}
	}
	if err := w.Run(t.Context(), nil); err == nil {
		t.Error("Run with no handler")
	}
}

// REPLACE that finds a row deletes it without a DELETE trigger (SQLite's
// recursive_triggers is off): only the INSERT has a change. INSERT ... ON
// CONFLICT DO UPDATE has an UPDATE. docs/watcher.md says so.
func TestReplace(t *testing.T) {
	db, _ := openDB(t)
	mustExec(t, db, `CREATE UNIQUE INDEX orders_note ON orders (note)`)
	w := newWatcher(t, db, "orders", Columns("status"))
	mustExec(t, db, `INSERT INTO orders (id, status, note) VALUES (1, 'a', 'x'), (2, 'b', 'y')`)
	mustExec(t, db, `REPLACE INTO orders (id, status) VALUES (1, 'c')`)                      // the primary key
	mustExec(t, db, `INSERT OR REPLACE INTO orders (id, status, note) VALUES (3, 'd', 'y')`) // a unique index
	mustExec(t, db, `INSERT INTO orders (id, status) VALUES (1, 'e') ON CONFLICT (id) DO UPDATE SET status = excluded.status`)
	got := start(t, w, nil).wait(t, 5)
	want := []string{"INSERT 1", "INSERT 2", "INSERT 1", "INSERT 3", "UPDATE 1"}
	for i, c := range got {
		if s := c.Op.String() + " " + string(rune('0'+ids(t, []*Change{c})[0])); s != want[i] {
			t.Errorf("change %d: %s, want %s", i, s, want[i])
		}
	}
	if n := count(t, db, `SELECT count(*) FROM orders WHERE id = 2`); n != 0 {
		t.Fatal("REPLACE kept row 2")
	}
}

// New is the row as the statement left it: a trigger of the program that
// sets updated_at after it makes a second change, and the first has the
// old updated_at. docs/watcher.md says so.
func TestNewIsTheStep(t *testing.T) {
	db, _ := openDB(t)
	mustExec(t, db, `ALTER TABLE orders ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0`)
	mustExec(t, db, `CREATE TRIGGER orders_touch AFTER UPDATE OF status ON orders BEGIN UPDATE orders SET updated_at = 9 WHERE id = NEW.id; END`)
	w := newWatcher(t, db, "orders", On(Update), Columns("status", "updated_at"))
	mustExec(t, db, `INSERT INTO orders (id, status) VALUES (1, 'a')`)
	mustExec(t, db, `UPDATE orders SET status = 'b' WHERE id = 1`)
	got := start(t, w, nil).wait(t, 2)
	news := []string{string(got[0].New), string(got[1].New)}
	have := map[string]bool{news[0]: true, news[1]: true}
	if !have[`{"id":1,"status":"b","updated_at":0}`] || !have[`{"id":1,"status":"b","updated_at":9}`] {
		t.Fatalf("changes %v, want one before the trigger of the program and one after", news)
	}
}

// List gives each table watched with its backlog, Stats one of them.
func TestStats(t *testing.T) {
	db, _ := openDB(t)
	mustExec(t, db, `CREATE TABLE users (id INTEGER PRIMARY KEY)`)
	newWatcher(t, db, "orders")
	newWatcher(t, db, "Users")
	mustExec(t, db, `INSERT INTO orders (id) VALUES (1), (2)`)
	time.Sleep(20 * time.Millisecond)
	l, err := List(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	if len(l) != 2 || l[0].Table != "orders" || l[0].Waiting != 2 || l[0].OldestWait <= 0 || l[1].Table != "users" || l[1].Waiting != 0 || l[1].Since.IsZero() {
		t.Fatalf("List: %+v", l)
	}
	s, err := Stats(t.Context(), db, "ORDERS")
	if err != nil || s.Waiting != 2 || s.Dead != 0 || s.Held != 0 {
		t.Fatalf("Stats: %+v, %v", s, err)
	}
	if _, err := Stats(t.Context(), db, "nope"); err == nil {
		t.Fatal("Stats of a table not watched")
	}
}
