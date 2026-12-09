// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

// A statement of the queue answered SQLITE_ABORT_ROLLBACK runs again in a
// transaction of its own. When the caller's context ends before that
// transaction commits, database/sql rolls it back, and Commit says only that
// the transaction is done: the error must say the context ended, as any
// other error of a context that ended does, so that Publish tells it apart.
func TestRerunContextEnds(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	query, args, err := q.statement([]byte("x"), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rerunHook = func(tx *sql.Tx) {
		cancel()
		tx.Rollback() // as database/sql does once the context ended
	}
	t.Cleanup(func() { rerunHook = nil })
	_, err = q.rerun(ctx, q.db, query, args...)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, sql.ErrTxDone) {
		t.Fatalf("the context ended before the commit: %v, want an error that is context.Canceled and sql.ErrTxDone", err)
	}
	if n := count(t, db, `SELECT count(*) FROM `+view(defaultTable)); n != 0 {
		t.Fatalf("%d rows, want none", n)
	}
	rerunHook = nil
	if _, err := q.rerun(t.Context(), q.db, query, args...); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT count(*) FROM `+view(defaultTable)); n != 1 {
		t.Fatalf("%d rows after a rerun that commits, want 1", n)
	}
}
