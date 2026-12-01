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
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/liustack/sqlite/internal/queuehook"
)

// A blockFn is the SQL function block(): a statement that calls it waits
// there until release is closed, holding the write lock.
type blockFn struct {
	in      chan struct{} // has a value once block() is called
	release chan struct{}
}

// blockingDB opens a database whose connections have block().
func blockingDB(t *testing.T) (*sql.DB, *blockFn) {
	t.Helper()
	b := &blockFn{in: make(chan struct{}, 1), release: make(chan struct{})}
	cn, err := NewConnector("file:"+mPath(t)+"?_pragma=busy_timeout(10000)", WithFunction("block", 0, func([]driver.Value) (driver.Value, error) {
		select {
		case b.in <- struct{}{}:
		default:
		}
		<-b.release
		return int64(1), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(cn)
	t.Cleanup(func() { db.Close() })
	t.Cleanup(func() {
		select {
		case <-b.release:
		default:
			close(b.release) // a test that failed before it did
		}
	})
	mExec(t, db, `CREATE TABLE t(x)`)
	return db, b
}

// batchOf runs first and then second in one batch of group commit, each in
// a goroutine of its own: a transaction holds the write lock while they
// queue, first before second, and commits once both wait. It gives their
// errors once they return, and that of the commit, whose connection runs
// the batch.
func batchOf(t *testing.T, db *sql.DB, first, second func() error) (a, b, committed <-chan error) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	queued := func(n int) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for waiting() < n {
			if time.Now().After(deadline) {
				tx.Rollback()
				t.Fatalf("%d of %d callers wait for the lock", waiting(), n)
			}
			time.Sleep(time.Millisecond)
		}
	}
	run := func(f func() error) <-chan error {
		ch := make(chan error, 1)
		go func() { ch <- f() }()
		return ch
	}
	a = run(first)
	queued(1)
	b = run(second)
	queued(2)
	c := make(chan error, 1)
	go func() { c <- tx.Commit() }()
	return a, b, c
}

// within gives the value of ch, failing the test if none comes within 5s.
func within(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("not within 5s: %s", what)
		return nil
	}
}

// A statement whose context has the mark of queuehook.NoInterrupt is not
// interrupted once it started: its context ends while it runs in a batch
// of group commit, and it runs to its end and gives its result, and the
// statement of another caller that ran before it in the batch commits.
// Without the mark the end of its context interrupts it, and the batch
// rolls back with it: the other caller gets SQLITE_ABORT_ROLLBACK.
func TestNoInterruptRunsToEnd(t *testing.T) {
	for _, marked := range []bool{true, false} {
		t.Run(fmt.Sprint("marked=", marked), func(t *testing.T) {
			db, b := blockingDB(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if marked {
				ctx = queuehook.NoInterrupt(ctx)
			}
			other, mine, committed := batchOf(t, db, func() error {
				_, err := db.Exec(`INSERT INTO t VALUES (1)`)
				return err
			}, func() error {
				// SQLite sees an interrupt as it loops: three rows, block()
				// in the first.
				_, err := db.ExecContext(ctx, `INSERT INTO t WITH RECURSIVE c(x) AS (SELECT block() UNION ALL SELECT x + 1 FROM c WHERE x < 3) SELECT x FROM c`)
				return err
			})
			select {
			case <-b.in:
			case <-time.After(5 * time.Second):
				t.Fatal("block() was not called within 5s")
			}
			cancel()
			time.Sleep(100 * time.Millisecond) // an interrupt would have come
			close(b.release)
			errMine := within(t, mine, "the statement that calls block() returns")
			errOther := within(t, other, "the statement before it returns")
			if err := within(t, committed, "the transaction that held the lock commits"); err != nil {
				t.Fatal(err)
			}
			n := mCount(t, db, `SELECT count(*) FROM t`)
			if marked {
				if errMine != nil || errOther != nil {
					t.Fatalf("the marked statement got %v, the one before it %v, want both to commit", errMine, errOther)
				}
				if n != 4 {
					t.Fatalf("t has %d rows, want 4", n)
				}
				return
			}
			if !errors.Is(errMine, context.Canceled) {
				t.Fatalf("the cancelled statement got %v", errMine)
			}
			wantRolledBack(t, errOther)
			if n != 0 {
				t.Fatalf("t has %d rows, want none", n)
			}
		})
	}
}

// A statement whose context has the mark of queuehook.NoInterrupt still
// leaves when its context ends before it started: it waits in a batch of
// group commit behind a statement that calls a Go function that does not
// return, and its caller gets the error of the context at once. It never
// runs.
func TestNoInterruptLeavesBeforeStart(t *testing.T) {
	for _, marked := range []bool{true, false} {
		t.Run(fmt.Sprint("marked=", marked), func(t *testing.T) {
			db, b := blockingDB(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if marked {
				ctx = queuehook.NoInterrupt(ctx)
			}
			other, mine, committed := batchOf(t, db, func() error {
				_, err := db.Exec(`INSERT INTO t VALUES (block())`)
				return err
			}, func() error {
				_, err := db.ExecContext(ctx, `INSERT INTO t VALUES (2)`)
				return err
			})
			select {
			case <-b.in:
			case <-time.After(5 * time.Second):
				t.Fatal("block() was not called within 5s")
			}
			cancel()
			if err := within(t, mine, "the statement waiting behind block() returns"); !errors.Is(err, context.Canceled) {
				t.Fatalf("the statement whose context ended as it waited got %v", err)
			}
			close(b.release)
			if err := within(t, other, "the statement that calls block() returns"); err != nil {
				t.Fatal(err)
			}
			if err := within(t, committed, "the transaction that held the lock commits"); err != nil {
				t.Fatal(err)
			}
			if n := mCount(t, db, `SELECT count(*) FROM t WHERE x = 2`); n != 0 {
				t.Fatalf("the statement that left wrote %d rows", n)
			}
		})
	}
}
