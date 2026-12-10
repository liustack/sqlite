// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/liustack/sqlite/internal/queuewatch"
)

// watchOpt is the option of package watcher, with c.
func watchOpt(c queuewatch.Config) Option { return queuewatch.Option(c).(Option) }

// The names of the queues of package watcher are its own: New refuses
// them, unless given its option.
func TestWatcherPrefix(t *testing.T) {
	db := openDB(t)
	for _, name := range []string{"watcher:orders", "watcher:"} {
		_, err := New(t.Context(), db, name)
		if err == nil || !strings.Contains(err.Error(), "watcher:") {
			t.Fatalf("New(%q): %v, want an error that says the names are kept for package watcher", name, err)
		}
	}
	if _, err := New(t.Context(), db, "Watcher:orders"); err != nil {
		t.Fatalf("New of another case: %v", err)
	}
	if _, err := New(t.Context(), db, "watcher:orders", watchOpt(queuewatch.Config{})); err != nil {
		t.Fatalf("New with the option of package watcher: %v", err)
	}
}

// The cleanup of a queue of package watcher keeps a message that waits,
// however long, and every dead message until it expires. It counts the
// ones that expire in the transaction that drops them, and drops none
// when the count fails.
func TestWatcherClean(t *testing.T) {
	db := openDB(t)
	if _, err := db.Exec(`CREATE TABLE counted (n INTEGER)`); err != nil {
		t.Fatal(err)
	}
	fail := false
	q := newQueue(t, db, "watcher:orders", watchOpt(queuewatch.Config{
		Expired: func(ctx context.Context, tx *sql.Tx, n int64) error {
			if fail {
				return errors.New("no count")
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO counted VALUES (?)`, n)
			return err
		},
	}), limited(func(l *limits) { l.stale, l.maxDead, l.batch = time.Hour, 2, 2 }))
	now := time.Now()
	waits := put(t, db, q.name, "", stateWaiting, now.Add(-8*24*time.Hour), "")
	held := put(t, db, q.name, "", stateTaken, now.Add(-8*24*time.Hour), "")
	var dead, old []int64
	for i := range 4 {
		dead = append(dead, put(t, db, q.name, "", stateDead, now.Add(-time.Duration(i+1)*time.Hour), ""))
	}
	for i := range 3 {
		old = append(old, put(t, db, q.name, "", stateDead, now.Add(-31*24*time.Hour-time.Duration(i)*time.Hour), ""))
	}

	fail = true
	q.cl.wait()
	if err := q.clean(t.Context()); err == nil || !strings.Contains(err.Error(), "no count") {
		t.Fatalf("clean with a count that fails: %v", err)
	}
	if n := count(t, db, `SELECT count(*) FROM `+view(defaultTable)+` WHERE dead_at IS NOT NULL`); n != 7 {
		t.Fatalf("%d dead messages after a count that failed, want the 7 there", n)
	}

	fail = false
	clean(t, q)
	in(t, db, stateWaiting, waits)
	in(t, db, stateTaken, held)
	in(t, db, stateDead, dead...)
	for _, id := range old {
		if n := count(t, db, `SELECT count(*) FROM `+view(defaultTable)+` WHERE id = ?`, id); n != 0 {
			t.Fatalf("dead message %d, expired, is still there", id)
		}
	}
	if n := count(t, db, `SELECT coalesce(sum(n), 0) FROM counted`); n != 3 {
		t.Fatalf("counted %d expired, want 3", n)
	}
	if n := count(t, db, `SELECT count(*) FROM counted`); n != 2 {
		t.Fatalf("%d counts, want one for each batch that dropped some (2)", n)
	}
}
