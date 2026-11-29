// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite_test

import (
	"context"
	"database/sql/driver"
	"path/filepath"
	"testing"
	"time"

	"github.com/liustack/sqlite"
)

// A program that uses the driver without database/sql can close a
// connection while rows of it are open. Close ends them: the connection
// closes, what a write with rows did is committed as when its rows are
// closed, and the write lock goes back. The rows and the statement then
// answer with an error.
func TestCloseWithOpenRows(t *testing.T) {
	const insert = `INSERT INTO t VALUES (1), (2), (3) RETURNING x`
	for _, tc := range []struct {
		name, query string
		prepared    bool
		noRows      bool
	}{
		{"a write prepared", insert, true, false},
		{"a write of QueryContext", insert, false, false},
		{"a read prepared", `SELECT x FROM t`, true, false},
		{"a read of QueryContext", `SELECT x FROM t`, false, false},
		{"a statement that never ran", insert, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := "file:" + filepath.Join(t.TempDir(), "t.db") + "?_pragma=busy_timeout(300)&_pragma=journal_mode(delete)&_txlock=deferred"
			db := openDB(t, dsn)
			if _, err := db.Exec(`CREATE TABLE t (x); INSERT INTO t VALUES (7), (8)`); err != nil {
				t.Fatal(err)
			}
			cn, err := sqlite.NewConnector(dsn)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			c, err := cn.Connect(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var st driver.Stmt
			var rows driver.Rows
			switch {
			case tc.noRows:
				st, err = c.(driver.ConnPrepareContext).PrepareContext(ctx, tc.query)
			case tc.prepared:
				if st, err = c.(driver.ConnPrepareContext).PrepareContext(ctx, tc.query); err != nil {
					t.Fatal(err)
				}
				rows, err = st.(driver.StmtQueryContext).QueryContext(ctx, nil)
			default:
				rows, err = c.(driver.QueryerContext).QueryContext(ctx, tc.query, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			dest := make([]driver.Value, 1)
			if rows != nil {
				if err := rows.Next(dest); err != nil {
					t.Fatal(err)
				}
			}

			if err := c.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			start := time.Now()
			if _, err := db.Exec(`INSERT INTO t VALUES (9)`); err != nil {
				t.Fatalf("a write on another connection, after %v: %v", time.Since(start), err)
			}
			var n int
			if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			want := 3
			if tc.query == insert && !tc.noRows {
				want = 6
			}
			if n != want {
				t.Errorf("%d rows in the table, want %d", n, want)
			}

			if rows != nil {
				if err := rows.Next(dest); err == nil {
					t.Error("Next gave a row after the connection closed")
				}
				if err := rows.Close(); err != nil {
					t.Errorf("rows.Close: %v", err)
				}
			}
			if st != nil {
				if _, err := st.(driver.StmtExecContext).ExecContext(ctx, nil); err == nil {
					t.Error("the statement ran after the connection closed")
				}
				if err := st.Close(); err != nil {
					t.Errorf("stmt.Close: %v", err)
				}
			}
		})
	}
}

// A connection that is closed answers what a program still asks of it, and
// of a transaction it began, with an error.
func TestUseAfterClose(t *testing.T) {
	dsn := "file:" + filepath.Join(t.TempDir(), "t.db") + "?_pragma=journal_mode(delete)&_txlock=deferred"
	cn, err := sqlite.NewConnector(dsn)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c, err := cn.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.(driver.ExecerContext).ExecContext(ctx, `CREATE TABLE t (x)`, nil); err != nil {
		t.Fatal(err)
	}
	tx, err := c.(driver.ConnBeginTx).BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.(driver.ExecerContext).ExecContext(ctx, `INSERT INTO t VALUES (1)`, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err == nil {
		t.Error("Commit gave no error")
	}
	if err := tx.Rollback(); err == nil {
		t.Error("Rollback gave no error")
	}
	if _, err := c.(driver.ConnPrepareContext).PrepareContext(ctx, `SELECT 1`); err == nil {
		t.Error("Prepare gave no error")
	}
	if _, err := c.(driver.ExecerContext).ExecContext(ctx, `INSERT INTO t VALUES (2)`, nil); err == nil {
		t.Error("Exec gave no error")
	}
	if _, err := c.(driver.QueryerContext).QueryContext(ctx, `SELECT 1`, nil); err == nil {
		t.Error("Query gave no error")
	}
	if _, err := c.(driver.ConnBeginTx).BeginTx(ctx, driver.TxOptions{}); err == nil {
		t.Error("BeginTx gave no error")
	}
	// The transaction was rolled back as the connection closed.
	db := openDB(t, dsn)
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d rows, %v", n, err)
	}
}
