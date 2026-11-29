// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite

import (
	"context"
	"database/sql"
	"testing"
)

// With a rollback journal, a connection whose try for the file fails
// against a reader is left with SQLite's PENDING lock, in a read
// transaction: no other connection gets the file until it lets go. It keeps
// the write lock of the process for as long, so that the other writers wait
// there, in their turn, and not in SQLite's busy handler.
func TestPendingKeepsTheWriteLock(t *testing.T) {
	ctx := context.Background()
	dsn := "file:" + mPath(t) + "?_pragma=journal_mode(delete)&_pragma=busy_timeout(100)&_txlock=deferred"
	db := mOpen(t, dsn)
	mExec(t, db, `CREATE TABLE t (x)`)
	reads := func() *sql.Conn {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		mExec(t, c, `BEGIN`)
		var n int
		if err := c.QueryRowContext(ctx, `SELECT count(*) FROM t`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return c
	}
	a, b := reads(), reads()
	if _, err := a.ExecContext(ctx, `BEGIN EXCLUSIVE`); err == nil {
		t.Fatal("BEGIN EXCLUSIVE beside a reader went through")
	}
	state := func() (writing bool, keepOut int32) {
		a.Raw(func(dc any) error {
			cn := dc.(*conn)
			writing, keepOut = cn.writing, cn.keepOut
			return nil
		})
		return
	}
	writing, keepOut := state()
	if keepOut == 0 {
		t.Skip("the connection was left without SQLite's PENDING lock")
	}
	if !writing {
		t.Error("a connection with SQLite's PENDING lock gave the write lock of the process back")
	}
	mExec(t, b, `ROLLBACK`)
	mExec(t, a, `ROLLBACK`)
	if writing, keepOut := state(); writing || keepOut != 0 {
		t.Errorf("after ROLLBACK: writing=%v, keepOut=%d", writing, keepOut)
	}
	mExec(t, db, `INSERT INTO t VALUES (1)`)
}
