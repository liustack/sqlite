// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/liustack/sqlite/internal/queuehook"
)

// lockOpen opens a database with a table t in each journal mode.
func lockOpen(t *testing.T, f func(t *testing.T, db *sql.DB)) {
	for _, mode := range []string{"wal", "delete"} {
		t.Run(mode, func(t *testing.T) {
			db := mOpen(t, "file:"+mPath(t)+"?_pragma=journal_mode("+mode+")")
			mExec(t, db, `CREATE TABLE t (x)`)
			f(t, db)
		})
	}
}

// writeBeside writes on another connection with 100 ms to do it, and says
// whether the write waited for the lock of the driver until its context
// ended. A write that got that lock while SQLite's is held waits in SQLite
// for the whole busy_timeout, whatever its context says.
func writeBeside(t *testing.T, db *sql.DB) (waited bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := db.ExecContext(ctx, `INSERT INTO t VALUES (100)`)
	switch {
	case err == nil:
		return false
	case errors.Is(err, context.DeadlineExceeded) && time.Since(start) < 2*time.Second:
		return true
	}
	t.Fatalf("a write on another connection: %v after %v", err, time.Since(start))
	return false
}

// SQLite commits an autocommit write when the last statement of the
// connection that writes is done. One with rows (INSERT ... RETURNING) is
// done when its rows are read or closed, so another write on the connection
// before that has not committed when it returns, and the connection keeps
// the write lock: a writer let in would find SQLite's lock held.
func TestWriteLockKeptWithRowsOfAWriteOpen(t *testing.T) {
	lockOpen(t, func(t *testing.T, db *sql.DB) {
		ctx := t.Context()
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		rows, err := c.QueryContext(ctx, `INSERT INTO t VALUES (1), (2) RETURNING x`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		if !rows.Next() {
			t.Fatalf("no row: %v", rows.Err())
		}
		mExec(t, c, `INSERT INTO t VALUES (3)`)
		if n := mCount(t, db, `SELECT count(*) FROM t`); n != 0 {
			t.Fatalf("another connection sees %d rows before the commit", n)
		}
		if !writeBeside(t, db) {
			t.Fatal("another connection wrote while the transaction was open")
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

// With the rows of two writes open, the lock goes back when the second of
// them is closed, whichever that is.
func TestWriteLockKeptUntilLastRowsOfAWrite(t *testing.T) {
	lockOpen(t, func(t *testing.T, db *sql.DB) {
		for _, firstClosed := range []int{0, 1} {
			ctx := t.Context()
			c, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var rows [2]*sql.Rows
			for i := range rows {
				rows[i], err = c.QueryContext(ctx, `INSERT INTO t VALUES (1), (2) RETURNING x`)
				if err != nil {
					t.Fatal(err)
				}
				if !rows[i].Next() {
					t.Fatalf("no row: %v", rows[i].Err())
				}
			}
			if err := rows[firstClosed].Close(); err != nil {
				t.Fatal(err)
			}
			if !writeBeside(t, db) {
				t.Fatalf("another connection wrote with the rows of a write open (closed first: %d)", firstClosed)
			}
			if err := rows[1-firstClosed].Close(); err != nil {
				t.Fatal(err)
			}
			if writeBeside(t, db) {
				t.Fatalf("the write lock was not given back (closed first: %d)", firstClosed)
			}
			c.Close()
		}
	})
}

// The rows of a read do not keep the lock: a write on a connection that
// still reads commits when it ends.
func TestWriteLockGivenBackWithRowsOfAReadOpen(t *testing.T) {
	db := mOpen(t, "file:"+mPath(t)+"?_pragma=journal_mode(wal)")
	mExec(t, db, `CREATE TABLE t (x)`)
	mExec(t, db, `INSERT INTO t VALUES (1), (2)`)
	ctx := t.Context()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	rows, err := c.QueryContext(ctx, `SELECT x FROM t`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatalf("no row: %v", rows.Err())
	}
	mExec(t, c, `INSERT INTO t VALUES (3)`)
	if writeBeside(t, db) {
		t.Fatal("a connection that reads kept the write lock after its write")
	}
	if n := mCount(t, db, `SELECT count(*) FROM t`); n != 4 {
		t.Fatalf("%d rows, want 4", n)
	}
}

// The signal of a marked write fires when the write is committed, which is
// when the rows of the other write of the connection are closed.
func TestQueueSignalWaitsForRowsOfAWrite(t *testing.T) {
	db := mOpen(t, "file:"+mPath(t)+"?_pragma=journal_mode(wal)")
	mExec(t, db, `CREATE TABLE t (x)`)
	s := signalOf(t, db)
	ctx := t.Context()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	rows, err := c.QueryContext(ctx, `INSERT INTO t VALUES (1), (2) RETURNING x`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatalf("no row: %v", rows.Err())
	}
	_, ch := s.Wait()
	mExec(t, c, `INSERT INTO t VALUES (?)`, 3, queuehook.Wake{})
	if fired(ch, 50*time.Millisecond) {
		t.Fatalf("the signal fired with %d rows committed", mCount(t, db, `SELECT count(*) FROM t`))
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if !fired(ch, time.Second) {
		t.Fatal("the signal did not fire when the write was committed")
	}
	if n := mCount(t, db, `SELECT count(*) FROM t`); n != 3 {
		t.Fatalf("%d rows, want 3", n)
	}
}
