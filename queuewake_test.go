// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

// A statement prepared before a queue listed the table its trigger inserts
// into wakes the queues once it runs, on every path a statement runs by: a
// write the connection kept, a *sql.Stmt, Exec and Query, alone, on a
// connection that changed itself, and in a transaction that commits.
func TestQueueSignalStatementBeforeQueue(t *testing.T) {
	const ins = `INSERT INTO orders VALUES (?)`
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		private bool // the connection changed itself before the statement
		// before runs before the table is listed, and gives what runs after.
		before func(t *testing.T, db *sql.DB) func(t *testing.T, db *sql.DB)
	}{
		{"kept, alone", false, func(t *testing.T, db *sql.DB) func(*testing.T, *sql.DB) {
			mExec(t, db, ins, 1)
			return func(t *testing.T, db *sql.DB) { mExec(t, db, ins, 2) }
		}},
		{"kept, transaction", false, func(t *testing.T, db *sql.DB) func(*testing.T, *sql.DB) {
			mExec(t, db, ins, 1)
			return func(t *testing.T, db *sql.DB) { inTx(t, db, func(tx *sql.Tx) { mExec(t, tx, ins, 2) }) }
		}},
		{"stmt, transaction", false, func(t *testing.T, db *sql.DB) func(*testing.T, *sql.DB) {
			st := prepared(t, db, ins)
			return func(t *testing.T, db *sql.DB) {
				inTx(t, db, func(tx *sql.Tx) {
					if _, err := tx.Stmt(st).Exec(2); err != nil {
						t.Fatal(err)
					}
				})
			}
		}},
		{"stmt, changed connection", true, func(t *testing.T, db *sql.DB) func(*testing.T, *sql.DB) {
			st := prepared(t, db, ins)
			return func(t *testing.T, db *sql.DB) {
				if _, err := st.Exec(2); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{"query, changed connection", true, func(t *testing.T, db *sql.DB) func(*testing.T, *sql.DB) {
			st := prepared(t, db, ins+` RETURNING x`)
			return func(t *testing.T, db *sql.DB) {
				var x int
				if err := st.QueryRow(2).Scan(&x); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{"query, transaction", false, func(t *testing.T, db *sql.DB) func(*testing.T, *sql.DB) {
			st := prepared(t, db, ins+` RETURNING x`)
			return func(t *testing.T, db *sql.DB) {
				inTx(t, db, func(tx *sql.Tx) {
					var x int
					if err := tx.Stmt(st).QueryRow(2).Scan(&x); err != nil {
						t.Fatal(err)
					}
				})
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := mOpen(t, mPath(t))
			db.SetMaxOpenConns(1)
			mExec(t, db, `CREATE TABLE q(x); CREATE TABLE orders(x);
				CREATE TRIGGER o AFTER INSERT ON orders BEGIN INSERT INTO q VALUES (new.x); END`)
			if tc.private {
				mExec(t, db, `PRAGMA cache_size = -4000`)
			}
			after := tc.before(t, db)
			c, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Raw(func(dc any) error {
				_, err := registerQueue(dc, "q", "n")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			c.Close()
			_, ch := signalOf(t, db).Wait()
			after(t, db)
			if !fired(ch, 500*time.Millisecond) {
				t.Fatal("the write did not wake the queues")
			}
		})
	}
}

// prepared prepares q on db and closes it with the test.
func prepared(t *testing.T, db *sql.DB, q string) *sql.Stmt {
	t.Helper()
	st, err := db.Prepare(q)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// inTx runs f in a transaction of db and commits it.
func inTx(t *testing.T, db *sql.DB, f func(tx *sql.Tx)) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	f(tx)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
