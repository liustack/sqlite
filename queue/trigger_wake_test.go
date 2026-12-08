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

	"github.com/liustack/sqlite"
)

// writesOf gives how the writes of the file of db stand in sqlite.Stats.
func writesOf(t *testing.T, db *sql.DB) sqlite.WriteStats {
	t.Helper()
	var path string
	if err := db.QueryRow(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&path); err != nil {
		t.Fatal(err)
	}
	for _, f := range sqlite.Stats().Files {
		if f.Path == path {
			return f.Writes
		}
	}
	t.Fatalf("no file %q in sqlite.Stats", path)
	return sqlite.WriteStats{}
}

// A row that a trigger inserts into the table of a queue wakes the Consume
// of this process at once, as a Publish does: New tells the driver the
// table is a queue's. Also when group commit runs the insert in a batch on
// another connection. The poll of Consume is an hour here: what Consume
// takes, it took because it was woken.
func TestConsumeWakesOnTrigger(t *testing.T) {
	for _, table := range []string{defaultTable, "Jobs_Table"} {
		t.Run(table, func(t *testing.T) {
			trials(t, func(t *testing.T, tr *trial) {
				db := openDB(t)
				tr.watch(t, db)
				var opts []Option
				if table != defaultTable {
					opts = append(opts, Table(table))
				}
				q := newQueue(t, db, "jobs", opts...)
				// The trigger names the table in another case of letters,
				// as SQLite lets it.
				if _, err := db.Exec(`CREATE TABLE h(x); CREATE TABLE orders(id INTEGER PRIMARY KEY, x);
					CREATE TRIGGER orders_ins AFTER INSERT ON orders BEGIN
						INSERT INTO ` + strings.ToUpper(table) + ` (queue, sub, state, run_at, body, published_at)
						VALUES ('jobs', '', 0, ` + nowMS + `, CAST(new.x AS BLOB), ` + nowMS + `);
					END`); err != nil {
					t.Fatal(err)
				}
				handled := make(chan time.Time, 64)
				// The batch holds its handlers until its merges are counted:
				// the acks of Consume are writes that merge too.
				var hold sync.RWMutex
				consume(t, q, func(ctx context.Context, m *Message) error {
					handled <- time.Now()
					hold.RLock()
					hold.RUnlock()
					return nil
				}, timed(func(t *timing) { t.poll = time.Hour }))
				took := func(what string, after time.Time) {
					t.Helper()
					select {
					case at := <-handled:
						tr.late(what+": handled", after, at, 0, 300*time.Millisecond)
					case <-time.After(5 * time.Second):
						t.Fatalf("%s: not handled", what)
					}
				}
				for i := range 3 {
					time.Sleep(time.Duration(50+100*i) * time.Millisecond) // Consume sleeps
					start := time.Now()
					if _, err := db.Exec(`INSERT INTO orders(x) VALUES (?)`, fmt.Sprint(i)); err != nil {
						t.Fatal(err)
					}
					took(fmt.Sprintf("insert %d alone", i), start)
				}

				// The inserts wait behind a transaction that writes another
				// table, and its connection runs them in a batch.
				const n = 8
				// The acks of the inserts alone are done: no message is left.
				deadline := time.Now().Add(5 * time.Second)
				for count(t, db, `SELECT count(*) FROM `+table) != 0 {
					if time.Now().After(deadline) {
						t.Fatal("the inserts alone are not acked")
					}
					time.Sleep(time.Millisecond)
				}
				hold.Lock()
				var once sync.Once
				release := func() { once.Do(hold.Unlock) }
				t.Cleanup(release) // a test that stops lets Consume stop
				time.Sleep(100 * time.Millisecond)
				tx, err := db.Begin()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec(`INSERT INTO h VALUES (1)`); err != nil {
					t.Fatal(err)
				}
				w0 := writesOf(t, db)
				errs := make(chan error, n)
				for i := range n {
					go func() {
						_, err := db.Exec(`INSERT INTO orders(x) VALUES (?)`, fmt.Sprint("batch", i))
						errs <- err
					}()
				}
				deadline = time.Now().Add(5 * time.Second)
				for writesOf(t, db).LockWaits-w0.LockWaits < n {
					if time.Now().After(deadline) {
						t.Fatal("the inserts do not wait for the write lock")
					}
					time.Sleep(time.Millisecond)
				}
				start := time.Now()
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				for range n {
					if err := <-errs; err != nil {
						t.Fatal(err)
					}
				}
				m := writesOf(t, db).Merged - w0.Merged
				release()
				if m != n {
					t.Fatalf("%d of %d inserts merged", m, n)
				}
				for i := range n {
					took(fmt.Sprintf("insert %d of the batch", i), start)
				}
			})
		})
	}
}
