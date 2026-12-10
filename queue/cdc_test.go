// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/liustack/sqlite/internal/queuecdc"
)

// cdcOpt is the option of package cdc, with c.
func cdcOpt(c *queuecdc.Config) Option { return queuecdc.Option(c).(Option) }

// The names of the queues of package cdc are its own: New refuses them,
// unless given its option.
func TestCDCPrefix(t *testing.T) {
	db := openDB(t)
	for _, name := range []string{"cdc:orders", "cdc:"} {
		_, err := New(t.Context(), db, name)
		if err == nil || !strings.Contains(err.Error(), "cdc:") {
			t.Fatalf("New(%q): %v, want an error that says the names are kept for package cdc", name, err)
		}
	}
	if _, err := New(t.Context(), db, "CDC:orders"); err != nil {
		t.Fatalf("New of another case: %v", err)
	}
	if _, err := New(t.Context(), db, "cdc:orders", cdcOpt(&queuecdc.Config{Retain: time.Hour})); err != nil {
		t.Fatalf("New with the option of package cdc: %v", err)
	}
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable+`_queues WHERE queue = 'cdc:orders' AND no_default AND retain = 3600000`); n != 1 {
		t.Fatal("the queue of package cdc has a default subscription, or does not keep its messages")
	}
}

// The cleanup of a queue of package cdc keeps a message that waits,
// however long, and every dead message until it expires. It counts those
// that expire for their subscription, in the transaction that drops them.
func TestCDCClean(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "cdc:orders", cdcOpt(&queuecdc.Config{Retain: time.Hour}),
		limited(func(l *limits) { l.stale, l.maxDead, l.batch = time.Hour, 2, 2 }))
	for _, s := range []string{"s", "t"} {
		if _, err := q.Subscribe(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	waits := put(t, db, q.name, "s", stateWaiting, now.Add(-8*24*time.Hour), "")
	held := put(t, db, q.name, "s", stateTaken, now.Add(-8*24*time.Hour), "")
	var dead, old []int64
	for i := range 4 {
		dead = append(dead, put(t, db, q.name, "s", stateDead, now.Add(-time.Duration(i+1)*time.Hour), ""))
	}
	for i := range 3 {
		old = append(old, put(t, db, q.name, "s", stateDead, now.Add(-31*24*time.Hour-time.Duration(i)*time.Hour), ""))
	}
	old = append(old, put(t, db, q.name, "t", stateDead, now.Add(-31*24*time.Hour), ""))

	clean(t, q)
	in(t, db, stateWaiting, waits)
	in(t, db, stateTaken, held)
	in(t, db, stateDead, dead...)
	for _, id := range old {
		if n := count(t, db, `SELECT count(*) FROM `+view(defaultTable)+` WHERE id = ?`, id); n != 0 {
			t.Fatalf("dead message %d, expired, is still there", id)
		}
	}
	for sub, want := range map[string]int{"s": 3, "t": 1} {
		if n := count(t, db, `SELECT expired FROM `+defaultTable+`_subs WHERE queue = ? AND sub = ?`, q.name, sub); n != want {
			t.Fatalf("subscription %s counted %d expired, want %d", sub, n, want)
		}
	}
}

// Of the Consumes of a subscription that see dead messages expired at once,
// one tells OnError of them, once.
func TestCDCLostOnce(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "cdc:orders", cdcOpt(&queuecdc.Config{Retain: time.Hour}))
	s, err := q.Subscribe(t.Context(), "s")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE `+defaultTable+`_subs SET expired = 2 WHERE queue = ? AND sub = 's'`, q.name); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var got []error
	f := func(err error) {
		mu.Lock()
		got = append(got, err)
		mu.Unlock()
	}
	consumers := make([]*consumer, 2)
	for i := range consumers {
		consumers[i] = &consumer{q: q, s: s, cfg: consumeConfig{onError: f}, notes: newNotifier(f, time.Second)}
	}
	// The second reads and writes between the read and the write of the
	// first.
	h := func() {
		lostHook.Store(nil)
		if err := consumers[1].lost(t.Context()); err != nil {
			t.Error(err)
		}
	}
	lostHook.Store(&h)
	defer lostHook.Store(nil)
	if err := consumers[0].lost(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, c := range consumers {
		eventually(t, 5*time.Second, "the errors given to OnError", func() bool { return c.notes.waiting() == 0 })
		c.notes.end()
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || !errors.Is(got[0], queuecdc.ErrChangesLost) || !strings.Contains(got[0].Error(), "2 dead changes expired") {
		t.Fatalf("OnError got %v, want one error for the 2 dead messages", got)
	}
	if n := count(t, db, `SELECT expired FROM `+defaultTable+`_subs WHERE queue = ? AND sub = 's'`, q.name); n != 0 {
		t.Fatalf("%d expired left to tell", n)
	}
}
