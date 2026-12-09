// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/liustack/sqlite"
)

// Publish called inside a transaction runs outside it, on another
// connection, and waits for the transaction to end: for the write lock it
// holds, and for a connection when the pool has only the one of the
// transaction. The wait ends within the busy timeout of the database (5
// seconds for a connection when it is 0), or when the caller's context
// ends first, with an error that says to use PublishTx. The transaction
// goes on, and PublishTx in it works.
// A time past its bound is explained by the disk or a stall (trials).
func TestPublishInTx(t *testing.T) {
	for _, c := range []struct {
		name    string
		busy    time.Duration // the busy timeout of the DSN, the driver's 5s if 0
		noBusy  bool          // the DSN sets a busy timeout of 0
		oneConn bool          // the pool has only the connection of the transaction
		ctx     time.Duration // the caller's context ends after this, if not 0
		want    time.Duration // how long Publish waits
	}{
		{name: "write lock", busy: 200 * time.Millisecond, want: 200 * time.Millisecond},
		{name: "one connection", busy: 200 * time.Millisecond, oneConn: true, want: 200 * time.Millisecond},
		{name: "write lock, context first", ctx: 100 * time.Millisecond, want: 100 * time.Millisecond},
		{name: "one connection, context first", oneConn: true, ctx: 100 * time.Millisecond, want: 100 * time.Millisecond},
		{name: "write lock, 5s", want: 5 * time.Second},
		{name: "one connection, 5s", oneConn: true, want: 5 * time.Second},
		// SQLite gives up on the write lock at once, the pool would wait
		// for ever.
		{name: "write lock, busy_timeout 0", noBusy: true},
		{name: "one connection, busy_timeout 0", noBusy: true, oneConn: true, want: 5 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			trials(t, func(t *testing.T, tr *trial) {
				var params []string
				if c.busy > 0 {
					params = append(params, fmt.Sprintf("_pragma=busy_timeout(%d)", c.busy.Milliseconds()))
				}
				if c.noBusy {
					params = append(params, "_pragma=busy_timeout(0)")
				}
				db := openDB(t, params...)
				tr.watch(t, db)
				if c.oneConn {
					db.SetMaxOpenConns(1)
				}
				q := newQueue(t, db, "jobs")
				tx, err := db.BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if _, err := tx.Exec(`CREATE TABLE users (name TEXT)`); err != nil {
					t.Fatal(err)
				}
				ctx := context.Background() // as a program may give
				if c.ctx > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, c.ctx)
					defer cancel()
				}
				done := make(chan error, 1)
				start := time.Now()
				go func() { done <- q.Publish(ctx, []byte("x")) }()
				select {
				case err = <-done:
				case <-time.After(c.want + 5*time.Second):
					t.Fatalf("Publish in a transaction still waits after %v", time.Since(start))
				}
				waited := time.Since(start)
				t.Logf("after %v: %v", waited, err)
				if err == nil || !strings.Contains(err.Error(), "PublishTx") {
					t.Fatalf("Publish in a transaction: %v, want an error that says to use PublishTx", err)
				}
				// The same wait comes when another writer, of this process or
				// another, holds the lock: the error must not say the
				// transaction is the cause.
				if !strings.Contains(err.Error(), "another writer") {
					t.Fatalf("Publish in a transaction: %v, want an error that names another writer as a cause too", err)
				}
				// The check the docs give for overload must match the wait that ended
				// by the timer of the queue, not one that ended by the caller's context.
				var se *sqlite.Error
				if busy := errors.As(err, &se) && se.Code() == sqlite.BUSY; busy != (c.ctx == 0) {
					t.Fatalf("%v: matches sqlite.BUSY is %v, want %v", err, busy, c.ctx == 0)
				}
				if errors.Is(err, context.DeadlineExceeded) != (c.ctx > 0) {
					t.Fatalf("%v: errors.Is context.DeadlineExceeded is %v, want it only when the caller's context ended", err, !(c.ctx > 0))
				}
				tr.late("Publish returned", start, start.Add(waited), c.want-10*time.Millisecond, c.want+time.Second)
				if err := q.PublishTx(t.Context(), tx, []byte("y")); err != nil {
					t.Fatalf("PublishTx in the transaction after: %v", err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				if rs := rowsOf(t, db, defaultTable, "1"); len(rs) != 1 || string(rs[0].body) != "y" {
					t.Fatalf("the rows: %+v, want the one of PublishTx", rs)
				}
			})
		})
	}
}

// Requeue and Delete wait for a connection and the write lock as Publish
// does, and when that wait runs out the error matches the check for
// sqlite.BUSY that the docs give, as Publish's does.
func TestDeadWaitIsBusy(t *testing.T) {
	db := openDB(t, "_pragma=busy_timeout(200)")
	q := newQueue(t, db, "jobs")
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`CREATE TABLE users (name TEXT)`); err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]func() (int, error){
		"Requeue": func() (int, error) { return q.Requeue(t.Context(), []int64{1}) },
		"Delete":  func() (int, error) { return q.Delete(t.Context(), []int64{1}) },
	} {
		_, err := f()
		var se *sqlite.Error
		if err == nil || !errors.As(err, &se) || se.Code() != sqlite.BUSY {
			t.Fatalf("%s while the write lock is held: %v, want an error that matches sqlite.BUSY", name, err)
		}
	}
}

// Unsubscribe waits for a connection for the transaction that removes the
// declaration up to the wait of the queue. When that runs out the error
// matches the check for sqlite.BUSY. When the caller's context ends first,
// it does not.
func TestUnsubscribeWaitIsBusy(t *testing.T) {
	for _, callerFirst := range []bool{false, true} {
		db := openDB(t, "_pragma=busy_timeout(200)")
		db.SetMaxOpenConns(1)
		q := newQueue(t, db, "jobs")
		subscribe(t, q, "a", "b")
		a := subOf(t, q, "a").(*Subscription)
		var held *sql.Conn
		undeclareHook = func() {
			c, err := db.Conn(t.Context())
			if err != nil {
				t.Error(err)
				return
			}
			held = c
		}
		ctx := t.Context()
		if callerFirst {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
		}
		err := a.Unsubscribe(ctx)
		undeclareHook = nil
		if held != nil {
			held.Close()
		}
		var se *sqlite.Error
		busy := errors.As(err, &se) && se.Code() == sqlite.BUSY
		t.Logf("caller's context first %v: %v", callerFirst, err)
		if err == nil || busy == callerFirst {
			t.Fatalf("Unsubscribe with no connection free (caller's context first %v): %v, matches sqlite.BUSY is %v", callerFirst, err, busy)
		}
	}
}
