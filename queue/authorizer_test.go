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
	got := make(chan string, 2)
	consume(t, q, func(ctx context.Context, m *Message) error {
		got <- string(m.Body)
		return nil
	})
	bodies := map[string]bool{}
	for range 2 {
		select {
		case b := <-got:
			bodies[b] = true
		case <-time.After(10 * time.Second):
			t.Fatalf("handled %v", bodies)
		}
	}
	if !bodies["one"] || !bodies["two"] {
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
