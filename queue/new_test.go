// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func names(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s%02d", prefix, i)
	}
	return out
}

func TestNew(t *testing.T) {
	db := openDB(t)
	ctx := t.Context()
	newQueue(t, db, "first") // the tables
	for _, c := range []struct {
		name string
		opts []Option
	}{
		{"", nil},
		{"q", []Option{Table("")}},
		{"q", []Option{Table("my queue")}},
		{"q", []Option{Table(`x"; DROP TABLE y; --`)}},
		{"q", []Option{Table("1abc")}},
		{"q", []Option{Table("sqlite_q")}},
		{"q", []Option{Subscriptions("")}},
		{"q", []Option{Subscriptions("a", "b", "a")}},
		{"q", []Option{Subscriptions("a"), Subscriptions("a")}},
		{"q", []Option{Subscriptions(names("s", 65)...)}},
	} {
		if _, err := New(ctx, db, c.name, c.opts...); err == nil {
			t.Errorf("New(%q) with bad options: no error", c.name)
		}
	}
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable+`_subs`); n != 0 {
		t.Fatalf("New with bad options declared %d subscriptions", n)
	}
	// Tables of those names that are something else.
	for _, s := range []string{
		`CREATE TABLE other (id INTEGER PRIMARY KEY, body BLOB)`,
		`CREATE TABLE mine2_subs (queue TEXT, name TEXT)`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	for _, table := range []string{"other", "mine2"} {
		if _, err := New(ctx, db, "q", Table(table)); err == nil {
			t.Errorf("New on table %s, which is not a queue's: no error", table)
		}
	}
	// A database with no file.
	mem, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	if _, err := New(ctx, mem, "q"); err == nil {
		t.Error("New on a memory database: no error")
	}
	// New twice is fine, and a queue of a table of its own keeps its
	// messages and subscriptions there.
	newQueue(t, db, "a")
	a := newQueue(t, db, "a")
	m := newQueue(t, db, "a", Table("mine"), Subscriptions("x"))
	publish(t, a, "for a")
	publish(t, m, "for mine")
	if rs := rowsOf(t, db, defaultTable, "1"); len(rs) != 1 || string(rs[0].body) != "for a" || rs[0].sub != "" {
		t.Fatalf("the rows of the default table: %+v", rs)
	}
	if rs := rowsOf(t, db, "mine", "1"); len(rs) != 1 || string(rs[0].body) != "for mine" || rs[0].sub != "x" {
		t.Fatalf("the rows of table mine: %+v", rs)
	}
	if s := subsOf(t, db, defaultTable, "a"); len(s) != 0 {
		t.Fatalf("the subscriptions of a in the default table: %q", s)
	}
}

// A message goes to each subscription declared when it is published: a
// subscription declared later does not get the messages before it. The
// declarations stay in the database.
func TestSubscriptions(t *testing.T) {
	db := openDB(t)
	before := time.Now()
	q := newQueue(t, db, "orders", Subscriptions("email", "billing"))
	after := time.Now()
	if s := subsOf(t, db, defaultTable, "orders"); !slices.Equal(s, []string{"billing", "email"}) {
		t.Fatalf("subscriptions: %q", s)
	}
	declared := func(sub string) int64 {
		t.Helper()
		var at int64
		if err := db.QueryRow(`SELECT declared_at FROM `+defaultTable+`_subs WHERE queue = 'orders' AND sub = ?`, sub).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	at := declared("email")
	if at < ms(before) || at > ms(after) {
		t.Fatalf("declared at %d, want between %d and %d", at, ms(before), ms(after))
	}
	publish(t, q, "first")
	rs := rowsOf(t, db, defaultTable, "queue = 'orders'")
	if len(rs) != 2 || rs[0].sub != "billing" || rs[1].sub != "email" || rs[0].id == rs[1].id ||
		string(rs[0].body) != "first" || string(rs[1].body) != "first" || rs[0].publishedAt != rs[1].publishedAt {
		t.Fatalf("the rows of the first message: %+v", rs)
	}
	// A process that only publishes declares nothing, and its messages go
	// to the subscriptions in the database.
	publish(t, newQueue(t, db, "orders"), "second")
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE CAST(body AS TEXT) = 'second' AND sub IN ('email', 'billing')`); n != 2 {
		t.Fatalf("the second message has %d rows, want 2", n)
	}
	// Declared again, a subscription stays as it was.
	time.Sleep(2 * time.Millisecond)
	newQueue(t, db, "orders", Subscriptions("email"))
	if declared("email") != at {
		t.Fatal("declared again, the subscription was declared anew")
	}
	// A subscription declared later gets what is published after.
	newQueue(t, db, "orders", Subscriptions("audit"))
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE sub = 'audit'`); n != 0 {
		t.Fatalf("audit has %d messages from before it was declared", n)
	}
	publish(t, q, "third")
	if rs := rowsOf(t, db, defaultTable, "CAST(body AS TEXT) = 'third'"); len(rs) != 3 || rs[0].sub != "audit" {
		t.Fatalf("the rows of the third message: %+v", rs)
	}
	// Another queue of the table has none.
	publish(t, newQueue(t, db, "jobs"), "job")
	if rs := rowsOf(t, db, defaultTable, "queue = 'jobs'"); len(rs) != 1 || rs[0].sub != "" {
		t.Fatalf("the rows of a queue with no subscriptions: %+v", rs)
	}
}

// A queue has at most 64 subscriptions. A New that would make more fails
// and declares none of its own.
// Unsubscribe removes a subscription and its messages at once, those dead
// too. A message with a key keeps it for 24 hours.
func TestUnsubscribe(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "orders", Subscriptions("a", "b"), limited(func(l *limits) { l.batch = 2 }))
	for i := range 5 {
		publish(t, q, fmt.Sprint(i))
	}
	publish(t, q, "keyed", Dedup("k"))
	put(t, db, "orders", "a", stateDead, time.Now(), "")
	put(t, db, "orders", "a", stateDead, time.Now(), "dead and keyed")
	start := time.Now()
	if err := q.Unsubscribe(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if subs := subsOf(t, db, defaultTable, "orders"); fmt.Sprint(subs) != "[b]" {
		t.Fatalf("subscriptions %v, want [b]", subs)
	}
	rs := rowsOf(t, db, defaultTable, "sub = 'a'")
	if len(rs) != 2 {
		t.Fatalf("a has %+v, want the two messages with a key kept for it", rs)
	}
	for _, r := range rs {
		kept(t, db, start.Add(24*time.Hour), r.id)
	}
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE sub = 'b' AND state = 0`); n != 6 {
		t.Fatalf("b has %d messages waiting, want 6", n)
	}
	publish(t, q, "after")
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE sub = 'a'`); n != 2 {
		t.Fatalf("a got a message once removed: %d rows", n)
	}
	if err := q.Consume(t.Context(), func(context.Context, *Message) error { return nil }, Sub("a")); err == nil || !strings.Contains(err.Error(), `"a"`) {
		t.Fatalf("Consume of a removed subscription: %v", err)
	}
	for _, name := range []string{"a", "c", ""} {
		if err := q.Unsubscribe(t.Context(), name); err == nil {
			t.Errorf("Unsubscribe(%q): no error", name)
		}
	}

	// What an Unsubscribe that stopped half way left, another finishes.
	left := put(t, db, "orders", "gone", stateWaiting, time.Now(), "")
	if err := q.Unsubscribe(t.Context(), "gone"); err != nil {
		t.Fatal(err)
	}
	gone(t, db, left)
}

func TestSubscriptionLimit(t *testing.T) {
	db := openDB(t)
	newQueue(t, db, "full", Subscriptions(names("s", 64)...))
	if _, err := New(t.Context(), db, "full", Subscriptions("one more")); err == nil || !strings.Contains(err.Error(), "64") {
		t.Fatalf("the 65th subscription: %v", err)
	}
	if s := subsOf(t, db, defaultTable, "full"); len(s) != 64 || slices.Contains(s, "one more") {
		t.Fatalf("%d subscriptions after the 65th was refused", len(s))
	}
	// Those that are there already count once.
	newQueue(t, db, "full", Subscriptions(names("s", 64)...))

	newQueue(t, db, "some", Subscriptions(names("s", 60)...))
	more := append(names("s", 2), names("t", 5)...)
	if _, err := New(t.Context(), db, "some", Subscriptions(more...)); err == nil {
		t.Fatal("60 and 5 more: no error")
	}
	if s := subsOf(t, db, defaultTable, "some"); len(s) != 60 {
		t.Fatalf("%d subscriptions after a New that would make 65", len(s))
	}
	newQueue(t, db, "some", Subscriptions(names("t", 4)...))
	if s := subsOf(t, db, defaultTable, "some"); len(s) != 64 {
		t.Fatalf("%d subscriptions, want 64", len(s))
	}
}

// Processes that declare subscriptions of one queue at once keep to the
// limit: each New declares all its names or none.
func TestSubscriptionLimitConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	newQueue(t, openPath(t, path), "q") // the tables
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		db := openPath(t, path)
		wg.Go(func() {
			_, errs[i] = New(t.Context(), db, "q", Subscriptions(names(fmt.Sprint("g", i, "-"), 10)...))
		})
	}
	wg.Wait()
	db := openPath(t, path)
	subs := subsOf(t, db, defaultTable, "q")
	ok := 0
	for i, err := range errs {
		mine := 0
		for _, s := range subs {
			if strings.HasPrefix(s, fmt.Sprint("g", i, "-")) {
				mine++
			}
		}
		switch {
		case err == nil && mine == 10:
			ok++
		case err != nil && mine == 0 && strings.Contains(err.Error(), "64"):
		default:
			t.Errorf("New %d: %v, with %d of its subscriptions declared", i, err, mine)
		}
	}
	if ok != 6 || len(subs) != 60 {
		t.Fatalf("%d of the New calls declared theirs, %d subscriptions: want 6 and 60", ok, len(subs))
	}
}

// The first time a queue gets named subscriptions, the messages of its
// default subscription that are not handled yet go to each of them: a
// process that only publishes may start before the one that declares them.
func TestSubscriptionsTakeOver(t *testing.T) {
	db := openDB(t)
	p := newQueue(t, db, "orders")
	publish(t, p, "a")
	publish(t, p, "b", Delay(time.Hour))
	publish(t, p, "c", Dedup("k"))
	// As a handler of the default subscription would leave them: one
	// taken and tried before, one done and kept for its key, one dead.
	if _, err := db.Exec(`INSERT INTO ` + defaultTable + ` (queue, sub, state, run_at, attempt, token, body, error, published_at)
		VALUES ('orders', '', 1, 9999999999999, 3, 42, CAST('taken' AS BLOB), 'failed', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ` + defaultTable + ` (queue, sub, state, run_at, attempt, body, dedup_key, published_at)
		VALUES ('orders', '', 2, 9999999999999, 1, x'', 'done', 1), ('orders', '', 3, 0, 20, CAST('dead' AS BLOB), NULL, 1)`); err != nil {
		t.Fatal(err)
	}
	before := rowsOf(t, db, defaultTable, "sub = '' AND state IN (0, 1)")
	start := time.Now()
	newQueue(t, db, "orders", Subscriptions("email", "billing"))
	if rs := rowsOf(t, db, defaultTable, "sub = ''"); len(rs) != 2 || rs[0].state != stateDone || rs[1].state != stateDead {
		t.Fatalf("left in the default subscription: %+v, want the done and the dead", rs)
	}
	for _, sub := range []string{"billing", "email"} {
		rs := rowsOf(t, db, defaultTable, "sub = ?", sub)
		if len(rs) != len(before) {
			t.Fatalf("%s has %d rows, want %d", sub, len(rs), len(before))
		}
		for i, r := range rs {
			b := before[i]
			if r.id <= b.id || r.queue != "orders" || r.state != stateWaiting || r.attempt != 0 || r.err.Valid ||
				!slices.Equal(r.body, b.body) || r.key != b.key || r.publishedAt != b.publishedAt {
				t.Fatalf("%s: %+v, from %+v", sub, r, b)
			}
			switch {
			case b.state == stateWaiting && r.runAt != b.runAt:
				t.Fatalf("%s: %q runs at %d, it was %d", sub, r.body, r.runAt, b.runAt)
			case b.state == stateTaken && (r.runAt < ms(start) || r.runAt > ms(time.Now())):
				t.Fatalf("%s: %q, taken, runs at %d, want now", sub, r.body, r.runAt)
			}
		}
	}
	// The key goes with the message.
	publish(t, p, "c again", Dedup("k"))
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE dedup_key = 'k'`); n != 2 {
		t.Fatalf("%d rows with the key, want 2", n)
	}
	// Only the first time: a subscription declared later gets nothing of
	// before, and the default subscription gets nothing new.
	newQueue(t, db, "orders", Subscriptions("audit"))
	publish(t, p, "d")
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE sub = 'audit'`); n != 1 {
		t.Fatalf("audit has %d rows, want 1", n)
	}
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE sub = ''`); n != 2 {
		t.Fatalf("the default subscription has %d rows, want 2", n)
	}
}
