// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

// A context that ends while a statement waits for a lock another process
// holds ends the wait: the call gives the error of the context then, and not
// "database is locked" once the busy timeout has run out.
func TestBusyWaitEndsWithContext(t *testing.T) {
	for _, tc := range []struct {
		name string
		// warm says the connection has read the schema before the peer
		// locks the file: then the statement waits as it runs. Without, it
		// waits as it is prepared, to read the schema.
		warm bool
		run  func(ctx context.Context, c *sql.Conn) error
	}{
		{"write", true, func(ctx context.Context, c *sql.Conn) error {
			_, err := c.ExecContext(ctx, `INSERT INTO t VALUES (1)`)
			return err
		}},
		{"read", true, func(ctx context.Context, c *sql.Conn) error {
			var n int
			return c.QueryRowContext(ctx, `SELECT count(*) FROM t`).Scan(&n)
		}},
		{"prepare", false, func(ctx context.Context, c *sql.Conn) error {
			var n int
			return c.QueryRowContext(ctx, `SELECT count(*) FROM t`).Scan(&n)
		}},
		{"prepare a write", false, func(ctx context.Context, c *sql.Conn) error {
			_, err := c.ExecContext(ctx, `INSERT INTO t VALUES (1)`)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := mPath(t)
			db := mOpen(t, "file:"+path+asSQLite)
			mExec(t, db, `CREATE TABLE t (x)`)
			c, err := db.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if tc.warm {
				mExec(t, c, `SELECT count(*) FROM t`)
			}
			p := startPeer(t, "driver", path)
			p.want(`BEGIN EXCLUSIVE`, "")

			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			start := time.Now()
			err = tc.run(ctx, c)
			d := time.Since(start)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("after %v: %v, want the error of the context", d, err)
			}
			if d > 2*time.Second {
				t.Errorf("the call returned after %v, the context ended after 200ms", d)
			}

			// The connection is as good as before.
			p.want(`ROLLBACK`, "")
			mExec(t, c, `INSERT INTO t VALUES (2)`)
		})
	}
}

// busyEnds says err, which came after d, is the error of a context that
// ended after 200 ms, and not SQLite's once the busy timeout was over.
func busyEnds(t *testing.T, err error, d time.Duration) {
	t.Helper()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("after %v: %v, want the error of the context", d, err)
	}
	if d > 2*time.Second {
		t.Errorf("the call returned after %v, the context ended after 200ms", d)
	}
}

// The same for the two calls that run a statement of their own: BeginTx,
// whose BEGIN IMMEDIATE takes SQLite's write lock, and the opening of a
// connection, whose PRAGMAs may read the file.
func TestBusyWaitEndsWithContextBeginAndConnect(t *testing.T) {
	path := mPath(t)
	db := mOpen(t, "file:"+path+"?_pragma=journal_mode(delete)&_txlock=immediate")
	mExec(t, db, `CREATE TABLE t (x)`)
	c, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	mExec(t, c, `SELECT count(*) FROM t`)
	p := startPeer(t, "driver", path)
	p.want(`BEGIN EXCLUSIVE`, "")

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	start := time.Now()
	tx, err := c.BeginTx(ctx, nil)
	busyEnds(t, err, time.Since(start))
	cancel()
	if err == nil {
		tx.Rollback()
	}

	fresh := mOpen(t, "file:"+path+"?_pragma=journal_mode(PERSIST)")
	ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
	start = time.Now()
	fc, err := fresh.Conn(ctx)
	busyEnds(t, err, time.Since(start))
	cancel()
	if err == nil {
		fc.Close()
	}

	p.want(`ROLLBACK`, "")
	tx, err = c.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	mExec(t, tx, `INSERT INTO t VALUES (2)`)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// PRAGMA busy_timeout puts SQLite's own busy handler back, which waits out
// the timeout whatever the context: as SQLite prepares the PRAGMA, and that
// is also in the step of a statement that runs a second time. The driver's
// handler is back after each.
func TestBusyWaitEndsWithContextAfterPragma(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(t *testing.T, c *sql.Conn)
	}{
		{"exec", func(t *testing.T, c *sql.Conn) {
			mExec(t, c, `PRAGMA busy_timeout=4000`)
		}},
		{"a statement run twice", func(t *testing.T, c *sql.Conn) {
			s, err := c.PrepareContext(context.Background(), `PRAGMA busy_timeout=4000`)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			for range 2 {
				var n int
				if err := s.QueryRowContext(context.Background()).Scan(&n); err != nil || n != 4000 {
					t.Fatalf("busy_timeout: %d %v", n, err)
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := mPath(t)
			db := mOpen(t, "file:"+path+asSQLite)
			mExec(t, db, `CREATE TABLE t (x)`)
			c, err := db.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			mExec(t, c, `SELECT count(*) FROM t`)
			tc.set(t, c)
			p := startPeer(t, "driver", path)
			p.want(`BEGIN EXCLUSIVE`, "")

			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			start := time.Now()
			_, err = c.ExecContext(ctx, `INSERT INTO t VALUES (1)`)
			busyEnds(t, err, time.Since(start))
			p.want(`ROLLBACK`, "")
		})
	}
}
