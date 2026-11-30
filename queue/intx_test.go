// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Publish called inside a transaction runs outside it, on another
// connection, and waits for the transaction to end: for the write lock it
// holds, and for a connection when the pool has only the one of the
// transaction. The wait ends within the busy timeout of the database, or
// when the caller's context ends first, with an error that says to use
// PublishTx. The transaction goes on, and PublishTx in it works.
func TestPublishInTx(t *testing.T) {
	for _, c := range []struct {
		name    string
		busy    time.Duration // the busy timeout of the DSN, the driver's 5s if 0
		oneConn bool          // the pool has only the connection of the transaction
		ctx     time.Duration // the caller's context ends after this, if not 0
	}{
		{name: "write lock", busy: 200 * time.Millisecond},
		{name: "one connection", busy: 200 * time.Millisecond, oneConn: true},
		{name: "write lock, context first", ctx: 100 * time.Millisecond},
		{name: "one connection, context first", oneConn: true, ctx: 100 * time.Millisecond},
		{name: "write lock, 5s"},
		{name: "one connection, 5s", oneConn: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var params []string
			if c.busy > 0 {
				params = append(params, fmt.Sprintf("_pragma=busy_timeout(%d)", c.busy.Milliseconds()))
			}
			db := openDB(t, params...)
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
			ctx := t.Context()
			if c.ctx > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, c.ctx)
				defer cancel()
			}
			start := time.Now()
			err = q.Publish(ctx, []byte("x"))
			waited := time.Since(start)
			t.Logf("after %v: %v", waited, err)
			want := c.busy
			switch {
			case c.ctx > 0:
				want = c.ctx
			case want == 0:
				want = 5 * time.Second
			}
			if err == nil || !strings.Contains(err.Error(), "PublishTx") {
				t.Fatalf("Publish in a transaction: %v, want an error that says to use PublishTx", err)
			}
			if errors.Is(err, context.DeadlineExceeded) != (c.ctx > 0) {
				t.Fatalf("%v: errors.Is context.DeadlineExceeded is %v, want it only when the caller's context ended", err, !(c.ctx > 0))
			}
			if waited < want-10*time.Millisecond || waited > want+time.Second {
				t.Fatalf("Publish waited %v, want %v", waited, want)
			}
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
	}
}
