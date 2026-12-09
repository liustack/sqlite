// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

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

// depthDB opens the database at path on a connector whose triggers fire
// triggers at most depth deep.
func depthDB(t *testing.T, path string, depth int) *sql.DB {
	t.Helper()
	cn, err := sqlite.NewConnector("file:"+filepath.ToSlash(path), sqlite.WithLimit(sqlite.LimitTriggerDepth, depth))
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(cn)
	t.Cleanup(func() { db.Close() })
	return db
}

// The triggers of the queue fire one another two deep: a result deletes a
// delivery, whose trigger deletes the message, whose trigger deletes the
// rest. A trigger of the program that publishes, as those of package
// watcher do, fires the trigger that makes the deliveries. A queue works
// on a connector whose LimitTriggerDepth is 2.
func TestTriggerDepth2(t *testing.T) {
	db := depthDB(t, filepath.Join(t.TempDir(), "q.db"), 2)
	q := newQueue(t, db, "jobs", Subscriptions("a", "b"))
	if _, err := db.Exec(`CREATE TABLE orders (x TEXT);
		CREATE TRIGGER orders_ins AFTER INSERT ON orders BEGIN
			INSERT INTO ` + defaultTable + ` (queue, run_at, body, published_at)
			VALUES ('jobs', ` + nowMS + `, CAST(NEW.x AS BLOB), ` + nowMS + `);
		END`); err != nil {
		t.Fatal(err)
	}
	publish(t, q, "x", Dedup("k"))
	if _, err := db.Exec(`INSERT INTO orders VALUES ('y')`); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"a", "b"} {
		got := &bodies{}
		r := consume(t, q, func(_ context.Context, m *Message) error {
			got.add(string(m.Body))
			return nil
		}, Sub(sub))
		eventually(t, 10*time.Second, sub+" handled both", func() bool {
			s := statsOf(t, q)[sub]
			return s.Waiting+s.Delayed+s.Held+s.Dead == 0
		})
		if g := got.all(); len(g) != 2 {
			t.Fatalf("%s got %v", sub, g)
		}
		r.cancel()
		if err := r.wait(t, 10*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	if !empty(t, q) {
		t.Fatalf("left: %+v", statsOf(t, q))
	}
	if n := count(t, db, `SELECT count(*) FROM main.`+defaultTable); n != 0 {
		t.Fatalf("%d messages left", n)
	}
	if _, ok := freedAt(t, db, "jobs", "k"); !ok {
		t.Fatal("the key is not kept")
	}
}

// New refuses a connector whose triggers may fire triggers only 1 deep,
// with or without named subscriptions, before it runs any SQL: there each
// result of a handler would fail, and a message would come again and again.
func TestTriggerDepth1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	for _, depth := range []int{0, 1} {
		db := depthDB(t, path, depth)
		for _, opts := range [][]Option{nil, {Subscriptions("a")}} {
			if _, err := New(t.Context(), db, "jobs", opts...); !errors.Is(err, queuehook.ErrTriggerDepth) {
				t.Errorf("New at depth %d with %d options: %v", depth, len(opts), err)
			}
		}
	}
	if n := count(t, openPath(t, path), `SELECT count(*) FROM sqlite_schema`); n != 0 {
		t.Errorf("%d objects in the database after New was refused", n)
	}
	// The last limit given is the one that holds.
	cn, err := sqlite.NewConnector("file:"+filepath.ToSlash(path),
		sqlite.WithLimit(sqlite.LimitTriggerDepth, 1), sqlite.WithLimit(sqlite.LimitTriggerDepth, 2))
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(cn)
	defer db.Close()
	newQueue(t, db, "jobs")
}
