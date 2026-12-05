// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/liustack/sqlite"
	"github.com/liustack/sqlite/internal/queuehook"
)

// A queue needs a database without an authorizer: its SQL is not the
// program's to rule. New refuses one with an authorizer before it runs any SQL, and so
// does PublishTx with a transaction of one. The queue of the program's own
// database of the file works beside it.
func TestAuthorizerRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	db := openPath(t, path)
	q := newQueue(t, db, "jobs")
	cn, err := sqlite.NewConnector("file:"+filepath.ToSlash(path), sqlite.WithAuthorizer(
		func(sqlite.AuthAction, string, string, string, string) (sqlite.AuthResult, error) {
			return sqlite.AuthAllow, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	ruled := sql.OpenDB(cn)
	defer ruled.Close()
	if _, err := New(t.Context(), ruled, "jobs"); !errors.Is(err, queuehook.ErrRuled) {
		t.Errorf("New on a database with an authorizer: %v", err)
	}
	tx, err := ruled.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.PublishTx(t.Context(), tx, []byte("x")); err == nil {
		t.Error("PublishTx in a transaction of a database with an authorizer")
	}
	tx.Rollback()
	publish(t, q, "y")
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM _liustack_queue`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d messages %v", n, err)
	}
}
