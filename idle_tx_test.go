// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// A BEGIN run with db.Exec and never ended leaves its connection in a
// transaction as it goes back to the pool of database/sql. The connection
// must not wait there with the write lock until it is next taken: another
// connection writes at once.
func TestIdleConnInTransactionGivesTheLockBack(t *testing.T) {
	for _, begin := range []string{"BEGIN IMMEDIATE", "BEGIN EXCLUSIVE"} {
		t.Run(begin, func(t *testing.T) {
			db := openDB(t, "file:"+filepath.Join(t.TempDir(), "t.db")+"?_pragma=busy_timeout(300)&_pragma=journal_mode(delete)&_txlock=deferred")
			db.SetMaxOpenConns(2)
			if _, err := db.Exec(`CREATE TABLE t (x)`); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			other, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			// With other taken, this runs on the second connection.
			if _, err := db.Exec(begin); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			if _, err := other.ExecContext(ctx, `INSERT INTO t VALUES (2)`); err != nil {
				t.Fatalf("after %v: %v", time.Since(start), err)
			}
			if d := time.Since(start); d > 200*time.Millisecond {
				t.Errorf("the write waited %v", d)
			}
		})
	}
}

// A connection of sql.Conn stays in the transaction its program began with
// Exec: a Ping in the middle does not drop it.
func TestPingInsideARawTransaction(t *testing.T) {
	db := openDB(t, "file:"+filepath.Join(t.TempDir(), "t.db")+"?_pragma=journal_mode(delete)&_txlock=deferred")
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, q := range []string{`CREATE TABLE t (x)`, `BEGIN IMMEDIATE`, `INSERT INTO t VALUES (1)`} {
		if _, err := c.ExecContext(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	if err := c.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(ctx, `COMMIT`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d rows, %v", n, err)
	}
}
