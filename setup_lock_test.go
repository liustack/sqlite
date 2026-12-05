// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite

import (
	"context"
	"database/sql"
	"net/url"
	"testing"
	"time"
)

// A PRAGMA of the DSN with several statements may leave SQLite in a write
// transaction when it fails. The open fails, and the write lock the PRAGMA
// took must go back with the connection, or every later writer of the file
// waits for it.
func TestDSNPragmaFailInWriteGivesLockBack(t *testing.T) {
	path := "file:" + mPath(t)
	// A connection of the file that stays open keeps its write lock alive.
	db := mOpen(t, path)
	mExec(t, db, `CREATE TABLE t (x)`)

	pragma := "user_version(1);BEGIN IMMEDIATE;SELECT no_such_function()"
	bad, err := sql.Open("sqlite", path+"?_pragma="+url.QueryEscape(pragma))
	if err != nil {
		t.Fatal(err)
	}
	defer bad.Close()
	if err := bad.Ping(); err == nil {
		t.Fatal("the open with a failing PRAGMA worked")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, `INSERT INTO t VALUES (1)`); err != nil {
		t.Fatalf("write after the failed open: %v", err)
	}
}
