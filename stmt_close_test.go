// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite

import (
	"database/sql"
	"testing"
)

// A statement prepared on a sql.Conn is closed by database/sql when the
// program closes it, also with its rows still open. The rows go on, and the
// statement is finalized when they are closed, with the write lock given
// back then.
func TestStmtClosedBeforeItsRows(t *testing.T) {
	lockOpen(t, func(t *testing.T, db *sql.DB) {
		ctx := t.Context()
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		st, err := c.PrepareContext(ctx, `INSERT INTO t VALUES (1), (2) RETURNING x`)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := st.QueryContext(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		if !rows.Next() {
			t.Fatalf("no row: %v", rows.Err())
		}
		mExec(t, c, `INSERT INTO t VALUES (3)`)
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		if !writeBeside(t, db) {
			t.Fatal("another connection wrote with the rows of a write open")
		}
		var x, n int
		if err := rows.Scan(&x); err != nil || x != 1 {
			t.Fatalf("the first row: %d, %v", x, err)
		}
		for n = 1; rows.Next(); n++ {
		}
		if err := rows.Err(); err != nil || n != 2 {
			t.Fatalf("%d rows, %v: want 2", n, err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if writeBeside(t, db) {
			t.Fatal("the write lock was not given back when the rows were closed")
		}
		if n := mCount(t, db, `SELECT count(*) FROM t`); n != 4 {
			t.Fatalf("%d rows, want 4", n)
		}
	})
}

// The same for a statement that reads.
func TestReadStmtClosedBeforeItsRows(t *testing.T) {
	db := mOpen(t, mPath(t)+asSQLite)
	mExec(t, db, `CREATE TABLE t (x)`)
	mExec(t, db, `INSERT INTO t VALUES (1), (2), (3)`)
	ctx := t.Context()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	st, err := c.PrepareContext(ctx, `SELECT x FROM t ORDER BY x`)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := st.QueryContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	sum := 0
	for rows.Next() {
		var x int
		if err := rows.Scan(&x); err != nil {
			t.Fatal(err)
		}
		sum += x
	}
	if err := rows.Err(); err != nil || sum != 6 {
		t.Fatalf("the rows add up to %d, %v: want 6", sum, err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	// The connection is as good as before.
	mExec(t, c, `INSERT INTO t VALUES (4)`)
	if n := mCount(t, db, `SELECT count(*) FROM t`); n != 4 {
		t.Fatalf("%d rows, want 4", n)
	}
}
