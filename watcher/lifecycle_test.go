// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package watcher

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// Stop is for good. A Run of the table, here of another *sql.DB of the
// file as in another process, returns ErrStopped, and makes no trigger
// again. The changes not handled are deleted, and a write after Stop has
// none.
func TestStopIsFinal(t *testing.T) {
	db, path := openDB(t)
	other := openPath(t, path)
	w := newWatcher(t, other, "orders")
	r := start(t, w, func(ctx context.Context, c *Change) error { return errors.New("not yet") })
	mustExec(t, db, `INSERT INTO orders (id) VALUES (1), (2), (3)`)
	if err := Stop(t.Context(), db, "orders"); err != nil {
		t.Fatal(err)
	}
	if err := r.returned(t); !errors.Is(err, ErrStopped) {
		t.Fatalf("Run after Stop: %v, want ErrStopped", err)
	}
	if n := len(triggersOf(t, db)); n != 0 {
		t.Fatalf("%d triggers after Stop", n)
	}
	mustExec(t, db, `INSERT INTO orders (id) VALUES (4)`)
	if n := pending(t, db, "orders"); n != 0 {
		t.Fatalf("%d changes after Stop", n)
	}
	if n := count(t, db, `SELECT count(*) FROM _liustack_watch`); n != 0 {
		t.Fatalf("%d records after Stop", n)
	}
	if _, err := Stats(t.Context(), db, "orders"); err == nil {
		t.Fatal("Stats of a table no longer watched")
	}
	// A Run of a Watcher whose table was stopped since its New.
	if err := w.Run(t.Context(), func(context.Context, *Change) error { return nil }); !errors.Is(err, ErrStopped) {
		t.Fatalf("Run of a table stopped: %v", err)
	}
	if err := Stop(t.Context(), db, "orders"); err != nil {
		t.Fatalf("Stop again: %v", err)
	}
	// New starts afresh.
	w = newWatcher(t, other, "orders")
	mustExec(t, db, `INSERT INTO orders (id) VALUES (5)`)
	if got := ids(t, start(t, w, nil).wait(t, 1)); !slices.Equal(got, []int64{5}) {
		t.Fatalf("changes of rows %v after New again", got)
	}
}

// Stop deletes the changes written before it dropped the triggers, a batch
// at a time, and not those of a New made while it deletes. Stopped part
// way, as when its ctx ends, Stop again deletes the rest.
func TestStopBatches(t *testing.T) {
	db, _ := openDB(t)
	newWatcher(t, db, "orders")
	mustExec(t, db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 2500) INSERT INTO orders (id) SELECT i FROM n`)
	if n := pending(t, db, "orders"); n != 2500 {
		t.Fatalf("%d changes", n)
	}
	ctx, cancel := context.WithCancel(t.Context())
	batches := 0
	stopHook = func() {
		batches++
		if batches == 2 {
			cancel()
		}
	}
	defer func() { stopHook = nil }()
	if err := Stop(ctx, db, "orders"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stop with its ctx ended: %v", err)
	}
	if n := pending(t, db, "orders"); n != 1500 {
		t.Fatalf("%d changes after one batch, want 1500", n)
	}
	batches = 0
	stopHook = func() {
		batches++
		if batches == 1 {
			// Another process watches the table again, and writes.
			newWatcher(t, db, "orders")
			mustExec(t, db, `INSERT INTO orders (id) VALUES (3001), (3002)`)
		}
	}
	if err := Stop(t.Context(), db, "orders"); err != nil {
		t.Fatal(err)
	}
	if n := pending(t, db, "orders"); n != 2 {
		t.Fatalf("%d changes after the second Stop, want the 2 written after the New it did not see", n)
	}
	stopHook = nil
	if err := Stop(t.Context(), db, "orders"); err != nil {
		t.Fatal(err)
	}
	if n := pending(t, db, "orders"); n != 0 {
		t.Fatalf("%d changes after Stop", n)
	}
}

// Stop on a database where no table was ever watched writes nothing.
func TestStopNothing(t *testing.T) {
	db, _ := openDB(t)
	if err := Stop(t.Context(), db, "orders"); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT count(*) FROM sqlite_schema WHERE name LIKE '_liustack%'`); n != 0 {
		t.Fatalf("%d tables after Stop", n)
	}
	if l, err := List(t.Context(), db); err != nil || len(l) != 0 {
		t.Fatalf("List: %v, %v", l, err)
	}
}

// A migration that drops the table and makes it again drops its triggers.
// A Run that runs makes them again at its next check, and tells OnError
// that changes may be lost, and so does the first Run after a New that
// found them gone, as when the program stopped for the migration.
func TestMigration(t *testing.T) {
	db, _ := openDB(t)
	w := newWatcher(t, db, "orders", Columns("status"))
	r := start(t, w, nil)
	mustExec(t, db, `INSERT INTO orders (id, status) VALUES (1, 'a')`)
	r.wait(t, 1)
	migrate := func() {
		t.Helper()
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		for _, s := range []string{
			`CREATE TABLE orders_new (id INTEGER PRIMARY KEY, status TEXT NOT NULL DEFAULT '', total REAL, note TEXT, data BLOB, extra TEXT)`,
			`INSERT INTO orders_new (id, status, total, note, data) SELECT id, coalesce(status, ''), total, note, data FROM orders`,
			`DROP TABLE orders`,
			`ALTER TABLE orders_new RENAME TO orders`,
		} {
			mustExec(t, tx, s)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	migrate()
	err := r.waitErr(t, ErrChangesLost)
	if !strings.Contains(err.Error(), "lost its triggers") {
		t.Fatalf("OnError got %v", err)
	}
	if n := len(triggersOf(t, db)); n != 3 {
		t.Fatalf("%d triggers after Run made them again", n)
	}
	mustExec(t, db, `INSERT INTO orders (id, status) VALUES (2, 'b')`)
	if got := r.wait(t, 2); string(got[1].New) != `{"id":2,"status":"b"}` {
		t.Fatalf("change after the migration: %s", got[1].New)
	}
	if err := r.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}

	// The program stops, the migration runs, the program starts again.
	migrate()
	w = newWatcher(t, db, "orders", Columns("status"))
	r = start(t, w, nil)
	r.waitErr(t, ErrChangesLost)
	mustExec(t, db, `INSERT INTO orders (id, status) VALUES (3, 'c')`)
	r.wait(t, 1)
	if n := len(r.errors()); n != 1 {
		t.Fatalf("OnError got %d errors: %v", n, r.errors())
	}
}

// A table renamed takes its triggers with it, which would write changes of
// it under the old name. The package drops them, and New and Run of the old
// name say the table may have been renamed. Stop of the old name removes
// what is left of it, and the table watched under its new name, or a new
// table of the old name, are watched afresh.
func TestRename(t *testing.T) {
	db, _ := openDB(t)
	w := newWatcher(t, db, "orders")
	r := start(t, w, nil)
	mustExec(t, db, `ALTER TABLE orders RENAME TO archive`)
	err := r.returned(t)
	if err == nil || !strings.Contains(err.Error(), "renamed") || !strings.Contains(err.Error(), `"archive"`) {
		t.Fatalf("Run of a table renamed: %v", err)
	}
	if n := len(triggersOf(t, db)); n != 0 {
		t.Fatalf("%d triggers left on the table renamed", n)
	}
	mustExec(t, db, `INSERT INTO archive (id) VALUES (1)`)
	if n := pending(t, db, "orders"); n != 0 {
		t.Fatalf("%d changes of archive as orders", n)
	}
	if _, err := New(t.Context(), db, "orders"); err == nil || !strings.Contains(err.Error(), "no such table") {
		t.Fatalf("New of the old name: %v", err)
	}

	// New of the old name finds the triggers first.
	mustExec(t, db, `ALTER TABLE archive RENAME TO orders`)
	newWatcher(t, db, "orders")
	mustExec(t, db, `ALTER TABLE orders RENAME TO archive`)
	if _, err := New(t.Context(), db, "orders"); err == nil || !strings.Contains(err.Error(), "renamed") {
		t.Fatalf("New of the old name: %v", err)
	}
	if n := len(triggersOf(t, db)); n != 0 {
		t.Fatalf("%d triggers left on the table renamed", n)
	}

	// A new table of the old name, while the triggers are on the old table.
	mustExec(t, db, `ALTER TABLE archive RENAME TO orders`)
	newWatcher(t, db, "orders")
	mustExec(t, db, `ALTER TABLE orders RENAME TO archive`)
	mustExec(t, db, `CREATE TABLE orders (id INTEGER PRIMARY KEY)`)
	w = newWatcher(t, db, "orders")
	if tr := triggersOf(t, db); len(tr) != 3 || !strings.HasPrefix(tr[triggerName("orders", Insert)], "orders: ") {
		t.Fatalf("triggers %v", tr)
	}
	mustExec(t, db, `INSERT INTO archive (id) VALUES (2)`)
	mustExec(t, db, `INSERT INTO orders (id) VALUES (7)`)
	if got := ids(t, start(t, w, nil).wait(t, 1)); !slices.Equal(got, []int64{7}) {
		t.Fatalf("changes of rows %v", got)
	}

	if err := Stop(t.Context(), db, "orders"); err != nil {
		t.Fatal(err)
	}
	newWatcher(t, db, "archive")
	if l, err := List(t.Context(), db); err != nil || len(l) != 1 || l[0].Table != "archive" {
		t.Fatalf("List: %+v, %v", l, err)
	}
}

// A dead change stays until Requeue or DeleteDead, or until it expires.
// Those that expire are counted in the database, and the Run that sees the
// count grow tells OnError.
func TestDead(t *testing.T) {
	db, path := openDB(t)
	w := newWatcher(t, db, "orders")
	mustExec(t, db, `INSERT INTO orders (id) VALUES (1), (2), (3), (4)`)
	r := start(t, w, func(ctx context.Context, c *Change) error {
		if c.Attempt == 1 {
			return NoRetry(errors.New("bad row"))
		}
		return nil
	})
	eventually(t, 10*time.Second, "4 dead changes", func() bool {
		s, err := Stats(t.Context(), db, "orders")
		return err == nil && s.Dead == 4
	})
	if err := r.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	dead, err := Dead(t.Context(), db, "orders", 2)
	if err != nil {
		t.Fatal(err)
	}
	more, err := Dead(t.Context(), db, "orders", 10, After(dead[1].ID))
	if err != nil {
		t.Fatal(err)
	}
	dead = append(dead, more...)
	if got := ids(t, dead); !slices.Equal(got, []int64{1, 2, 3, 4}) || dead[0].Error != "bad row" || dead[0].Attempt != 1 || dead[0].Op != Insert {
		t.Fatalf("dead changes of rows %v, %+v", got, dead[0])
	}
	if n, err := Requeue(t.Context(), db, "orders", dead[0].ID); n != 1 || err != nil {
		t.Fatalf("Requeue: %d, %v", n, err)
	}
	if n, err := DeleteDead(t.Context(), db, "orders", dead[1].ID, dead[2].ID); n != 2 || err != nil {
		t.Fatalf("DeleteDead: %d, %v", n, err)
	}
	if n := count(t, db, `SELECT count(*) FROM orders`); n != 4 {
		t.Fatalf("DeleteDead deleted rows of the table: %d left", n)
	}
	r = start(t, w, nil)
	if got := r.wait(t, 1); got[0].ID != dead[0].ID || got[0].Attempt != 1 {
		t.Fatalf("change after Requeue: %+v", got[0])
	}
	if err := r.stop(t); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}

	// The last one expires once a Run cleans up.
	deadFor = 50 * time.Millisecond
	defer func() { deadFor = 0 }()
	time.Sleep(100 * time.Millisecond)
	// A new *sql.DB, as a process that starts: a process cleans each
	// queue up at most once a minute.
	other := openPath(t, path)
	w = newWatcher(t, other, "orders")
	r = start(t, w, nil)
	err = r.waitErr(t, ErrChangesLost)
	if !strings.Contains(err.Error(), "1 dead changes expired") {
		t.Fatalf("OnError got %v", err)
	}
	s, err := Stats(t.Context(), db, "orders")
	if err != nil {
		t.Fatal(err)
	}
	if s.Expired != 1 || s.Dead != 0 || s.Table != "orders" || s.Since.IsZero() {
		t.Fatalf("Stats %+v", s)
	}
	if _, err := Dead(t.Context(), db, "nope", 1); err == nil {
		t.Fatal("Dead of a table not watched")
	}
}

// migrate rebuilds orders as a migration that SQLite's ALTER TABLE cannot
// do: its triggers go with the old table.
func migrate(t *testing.T, db *sql.DB) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, s := range []string{
		`CREATE TABLE orders_new (id INTEGER PRIMARY KEY, status TEXT, total REAL, note TEXT, data BLOB)`,
		`INSERT INTO orders_new SELECT id, status, total, note, data FROM orders`,
		`DROP TABLE orders`,
		`ALTER TABLE orders_new RENAME TO orders`,
	} {
		mustExec(t, tx, s)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// The gap New finds is kept in the database until a Run gave it to
// OnError: a process that dies after New, or a program that only calls
// New, does not lose it. Stats shows it until then.
func TestGapKept(t *testing.T) {
	db, path := openDB(t)
	newWatcher(t, db, "orders")
	migrate(t, db)
	mustExec(t, db, `INSERT INTO orders (id) VALUES (1)`) // no change: no trigger
	newWatcher(t, db, "orders")                           // finds the gap, and the process dies
	other := openPath(t, path)
	w := newWatcher(t, other, "orders") // the next process: nothing to make
	s, err := Stats(t.Context(), other, "orders")
	if err != nil {
		t.Fatal(err)
	}
	if s.MissedAt.IsZero() {
		t.Fatalf("Stats %+v: no gap", s)
	}
	// A Run with no OnError leaves it for one that has one.
	ctx, cancel := context.WithTimeout(t.Context(), 3*checkEvery)
	defer cancel()
	if err := w.Run(ctx, func(context.Context, *Change) error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run: %v", err)
	}
	if s, err := Stats(t.Context(), other, "orders"); err != nil || s.MissedAt.IsZero() {
		t.Fatalf("Stats after a Run with no OnError: %+v, %v", s, err)
	}
	r := start(t, w, nil)
	if err := r.waitErr(t, ErrChangesLost); !strings.Contains(err.Error(), "lost its triggers") {
		t.Fatalf("OnError got %v", err)
	}
	eventually(t, 5*time.Second, "the gap cleared once reported", func() bool {
		s, err := Stats(t.Context(), other, "orders")
		return err == nil && s.MissedAt.IsZero()
	})
	r.stop(t)
	r = start(t, w, nil)
	mustExec(t, db, `INSERT INTO orders (id) VALUES (2)`)
	r.wait(t, 1)
	time.Sleep(3 * checkEvery)
	if n := len(r.errors()); n != 0 {
		t.Fatalf("the gap was reported again: %v", r.errors())
	}
}

// Each batch of Stop finds the changes of its table by an index of its
// queue: the messages of a watcher queue are not logged, so not in the
// index of the table of messages by queue and ID, and reading them by ID
// alone would walk the messages of every queue of the table.
func TestStopPlan(t *testing.T) {
	db, _ := openDB(t)
	newWatcher(t, db, "orders")
	rs, err := db.Query(`EXPLAIN QUERY PLAN `+stopSQL, queueName("orders"), 5, stopBatch)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var steps []string
	for rs.Next() {
		var id, parent, unused int
		var detail string
		if err := rs.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		steps = append(steps, detail)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	p := strings.Join(steps, "\n")
	t.Log(p)
	if strings.Contains(p, "SCAN main.") || strings.Contains(p, "rowid<") || strings.Contains(p, "(msg<") ||
		!strings.Contains(p, "(queue=?") {
		t.Fatalf("Stop does not find the changes by an index of their queue:\n%s", p)
	}
}
