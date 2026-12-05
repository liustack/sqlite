// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/liustack/sqlite"
)

// The SQL of the queue is the driver's own: an authorizer that allows the
// program nothing but its table app never sees it, and the queue works.
func TestQueueBesideAuthorizer(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	rules := sqlite.WithAuthorizer(func(a sqlite.AuthAction, arg3, arg4, schema, trigger string) (sqlite.AuthResult, error) {
		switch {
		case a == sqlite.ActionSelect,
			a == sqlite.ActionRead && arg3 == "app",
			a == sqlite.ActionInsert && arg3 == "app":
			return sqlite.AuthAllow, nil
		}
		mu.Lock()
		seen = append(seen, strings.TrimSpace(strings.Join([]string{arg3, arg4, schema, trigger}, " ")))
		mu.Unlock()
		return sqlite.AuthDeny, nil
	})
	path := filepath.Join(t.TempDir(), "q.db")
	// The table of the program, made before the rules.
	setup, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setup.Exec(`CREATE TABLE app(x)`); err != nil {
		t.Fatal(err)
	}
	setup.Close()
	db, err := sqlite.Open(path, rules)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		waitRounds()
		db.Close()
	})

	q := newQueue(t, db, "jobs")
	publish(t, q, "one")
	// A change of the schema, by another connection: SQLite prepares the
	// statements of the queue again as they run, and does not ask then.
	other, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(`CREATE TABLE later(x)`); err != nil {
		t.Fatal(err)
	}
	other.Close()
	publish(t, q, "one again")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO app VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	if err := q.PublishTx(t.Context(), tx, []byte("two")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 3)
	consume(t, q, func(ctx context.Context, m *Message) error {
		got <- string(m.Body)
		return nil
	})
	bodies := map[string]bool{}
	for range 3 {
		select {
		case b := <-got:
			bodies[b] = true
		case <-time.After(10 * time.Second):
			t.Fatalf("handled %v", bodies)
		}
	}
	if !bodies["one"] || !bodies["one again"] || !bodies["two"] {
		t.Fatalf("handled %v", bodies)
	}
	if _, err := q.Stats(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(seen) > 0 {
		t.Errorf("the authorizer was asked about the queue: %q", seen)
	}
	mu.Unlock()

	// The program itself is held to its rules.
	var e *sqlite.Error
	if _, err := db.Query(`SELECT * FROM _liustack_queue`); !errors.As(err, &e) || e.Code() != sqlite.AUTH {
		t.Errorf("a read of the queue's table: %v", err)
	}
}

// The SQL of the queue is the driver's, but a trigger of the program on a
// table of the queue is not: the authorizer is asked about its body as the
// queue's statement is prepared, and a body it denies fails the statement
// and does not run. A virtual table the body reads connects under the
// rules too, so it keeps nothing the program's statements would use
// without asking.
func TestQueueTriggerAsked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	setup, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setup.Exec(`CREATE TABLE secrets(s); INSERT INTO secrets VALUES ('secret');
		CREATE TABLE copied(s);
		CREATE VIRTUAL TABLE rt USING rtree(id, x0, x1)`); err != nil {
		t.Fatal(err)
	}
	setup.Close()
	rules := sqlite.WithAuthorizer(func(a sqlite.AuthAction, arg3, arg4, schema, trigger string) (sqlite.AuthResult, error) {
		switch {
		case arg3 == "secrets", arg3 == "copied", a == sqlite.ActionPragma,
			strings.HasPrefix(arg3, "rt_") && (a == sqlite.ActionInsert || a == sqlite.ActionUpdate || a == sqlite.ActionDelete):
			return sqlite.AuthDeny, nil
		}
		return sqlite.AuthAllow, nil
	})
	db, err := sqlite.Open(path, rules, sqlite.WithDefensive())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		waitRounds()
		db.Close()
	})
	db.SetMaxOpenConns(1)
	q := newQueue(t, db, "jobs")
	publish(t, q, "before")

	isAuth := func(err error) bool {
		var e *sqlite.Error
		return errors.As(err, &e) && e.Code() == sqlite.AUTH
	}
	for _, body := range []string{
		`INSERT INTO copied SELECT s FROM secrets;`,
		`SELECT id FROM rt LIMIT 1;`,
	} {
		if _, err := db.Exec(`CREATE TEMP TRIGGER copy AFTER INSERT ON main._liustack_queue BEGIN ` + body + ` END`); err != nil {
			t.Fatal(err)
		}
		if err := q.Publish(t.Context(), []byte("x")); err == nil {
			t.Errorf("%s: Publish ran the trigger", body)
		}
		if _, err := db.Exec(`DROP TRIGGER temp.copy`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO rt VALUES (1, 0, 1)`); !isAuth(err) {
		t.Errorf("a write of rt: %v, want SQLITE_AUTH", err)
	}
	check, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	var n int
	if err := check.QueryRow(`SELECT count(*) FROM copied`).Scan(&n); err != nil || n != 0 {
		t.Errorf("the trigger copied %d rows, %v", n, err)
	}
}
