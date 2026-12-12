// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"path/filepath"
	"testing"
)

// A read-only transaction leaves the statements the connection keeps as
// they were: SQLite does not prepare them again after it.
func TestReadOnlyTxKeepsStatements(t *testing.T) {
	c := memConn(t)
	mustExec(t, c, `CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT); INSERT INTO t VALUES (1, 'a')`)
	const q = `SELECT v FROM t WHERE id = ?`
	read := func() {
		t.Helper()
		r := openRows(t, c, q, int64(1))
		if got := drain(t, r); fmt.Sprint(got) != "[a]" {
			t.Fatalf("got %v", got)
		}
		r.Close()
	}
	read()
	s := c.queries[q]
	if s == nil {
		t.Fatal("the query is not kept")
	}
	before := s.s.Reprepares()
	for range 5 {
		tx, err := c.BeginTx(context.Background(), driver.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		read()
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		read()
	}
	if c.queries[q] != s {
		t.Fatal("the kept statement was replaced")
	}
	if n := s.s.Reprepares() - before; n != 0 {
		t.Errorf("SQLite prepared the kept statement again %d times in 5 read-only transactions", n)
	}
}

// A PRAGMA prepared before a read-only transaction and run inside it reads
// query_only as the transaction set it.
func TestReadOnlyTxPreparedPragma(t *testing.T) {
	db, err := Open("file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "p.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	s, err := db.Prepare("PRAGMA query_only")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var on int
	if err := tx.Stmt(s).QueryRow().Scan(&on); err != nil {
		t.Fatal(err)
	}
	if on != 1 {
		t.Errorf("PRAGMA query_only in a read-only transaction: %d, want 1", on)
	}
}

// SQLite lets a transaction turn PRAGMA query_only off. A read-only
// transaction that does, and then writes, waits for the write lock first as
// any write does, and does not write beside the writer that holds it.
func TestReadOnlyTxQueryOnlyOffWaitsForWriteLock(t *testing.T) {
	for _, mode := range []string{"wal", "delete"} {
		t.Run(mode, func(t *testing.T) {
			db := mOpen(t, "file:"+mPath(t)+"?_pragma=journal_mode("+mode+")")
			mExec(t, db, schemaH)
			mExec(t, db, `CREATE TABLE t(x)`)
			ctx := context.Background()
			holder, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Close()
			if err := behind(t, holder, func() error {
				tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
				if err != nil {
					return err
				}
				defer tx.Rollback()
				if _, err := tx.Exec(`PRAGMA query_only=OFF`); err != nil {
					return err
				}
				if _, err := tx.Exec(`INSERT INTO t VALUES (1)`); err != nil {
					return err
				}
				return tx.Commit()
			}); err != nil {
				t.Fatal(err)
			}
			if n := mCount(t, db, `SELECT count(*) FROM t`); n != 1 {
				t.Fatalf("t has %d rows, want 1", n)
			}
		})
	}
}
