// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A message published to a queue with no named subscription is one row of
// the default subscription, there when Publish returns.
func TestPublish(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "emails")
	before := time.Now()
	publish(t, q, "a")
	publish(t, q, "b")
	if err := q.Publish(t.Context(), nil); err != nil {
		t.Fatalf("Publish of a nil body: %v", err)
	}
	after := time.Now()
	rs := rowsOf(t, db, defaultTable, "1")
	if len(rs) != 3 {
		t.Fatalf("%d rows, want 3", len(rs))
	}
	for i, want := range []string{"a", "b", ""} {
		r := rs[i]
		if r.id != int64(i+1) || r.queue != "emails" || r.sub != "" || r.state != stateWaiting || r.attempt != 0 ||
			string(r.body) != want || r.body == nil || r.key.Valid || r.err.Valid {
			t.Fatalf("row %d: %+v, want body %q waiting in the default subscription", i, r, want)
		}
		if r.publishedAt < ms(before) || r.publishedAt > ms(after) || r.runAt != r.publishedAt {
			t.Fatalf("row %d published at %d to run at %d, want both between %d and %d", i, r.publishedAt, r.runAt, ms(before), ms(after))
		}
	}
	// A queue of the same table has rows of its own.
	publish(t, newQueue(t, db, "other"), "x")
	if rs := rowsOf(t, db, defaultTable, "queue = 'other'"); len(rs) != 1 || string(rs[0].body) != "x" {
		t.Fatalf("the rows of the other queue: %+v", rs)
	}
	// An id is not used again once the table is empty.
	if _, err := db.Exec(`DELETE FROM ` + defaultTable); err != nil {
		t.Fatal(err)
	}
	publish(t, q, "c")
	if rs := rowsOf(t, db, defaultTable, "1"); len(rs) != 1 || rs[0].id != 5 {
		t.Fatalf("after four messages that are gone: %+v, want id 5", rs)
	}
}

// A message published in a transaction is there once the transaction
// commits, and never if it is rolled back.
func TestPublishTx(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := q.PublishTx(ctx, tx, []byte("rolled back")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT count(*) FROM `+view(defaultTable)); n != 0 {
		t.Fatalf("%d rows after a rollback", n)
	}
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := q.PublishTx(ctx, tx, []byte("committed")); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT count(*) FROM `+view(defaultTable)); n != 0 {
		t.Fatalf("%d rows seen before the commit", n)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if rs := rowsOf(t, db, defaultTable, "1"); len(rs) != 1 || string(rs[0].body) != "committed" {
		t.Fatalf("after the commit: %+v", rs)
	}
	if err := q.PublishTx(ctx, nil, []byte("x")); err == nil {
		t.Fatal("PublishTx with no transaction: no error")
	}
}

// fired says whether ch is closed within d.
func fired(ch <-chan struct{}, d time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(d):
		return false
	}
}

// Publish wakes those of the process that wait on the file as it commits,
// and PublishTx as its transaction does.
func TestPublishWakes(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	_, ch := q.sig.Wait()
	publish(t, q, "x")
	if !fired(ch, time.Second) {
		t.Fatal("Publish did not fire the signal")
	}
	_, ch = q.sig.Wait()
	publish(t, q, "later", Delay(time.Hour)) // those that wait learn when it comes due
	if !fired(ch, time.Second) {
		t.Fatal("Publish of a delayed message did not fire the signal")
	}

	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, ch = q.sig.Wait()
	if err := q.PublishTx(t.Context(), tx, []byte("y")); err != nil {
		t.Fatal(err)
	}
	if fired(ch, 50*time.Millisecond) {
		t.Fatal("PublishTx fired the signal before the commit")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if !fired(ch, time.Second) {
		t.Fatal("the commit of PublishTx did not fire the signal")
	}
}

// Delay and At set when the message may be handed out, never earlier: the
// table keeps milliseconds, and the time is rounded up. A time that passed
// is now. Of the two, the last given counts.
func TestDelayAt(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	last := func() row {
		t.Helper()
		rs := rowsOf(t, db, defaultTable, "id = (SELECT max(id) FROM "+defaultTable+")")
		if len(rs) != 1 {
			t.Fatal("no row")
		}
		return rs[0]
	}
	for range 50 {
		publish(t, q, "soon", Delay(3*time.Millisecond+500*time.Microsecond))
		if r := last(); r.runAt-r.publishedAt < 4 || r.runAt-r.publishedAt > 5 {
			t.Fatalf("delayed 3.5ms: published at %d, runs at %d", r.publishedAt, r.runAt)
		}
	}
	at := time.Now().Add(time.Hour).Truncate(time.Millisecond).Add(500 * time.Microsecond)
	publish(t, q, "at", At(at))
	if r := last(); r.runAt != ms(at)+1 {
		t.Fatalf("At %v: runs at %d, want %d", at, r.runAt, ms(at)+1)
	}
	at = at.Add(500 * time.Microsecond)
	publish(t, q, "at the millisecond", At(at))
	if r := last(); r.runAt != ms(at) {
		t.Fatalf("At %v: runs at %d, want %d", at, r.runAt, ms(at))
	}
	for name, o := range map[string]PublishOption{
		"Delay(0)":        Delay(0),
		"Delay(-1s)":      Delay(-time.Second),
		"At(an hour ago)": At(time.Now().Add(-time.Hour)),
		"At(zero)":        At(time.Time{}),
	} {
		publish(t, q, name, o)
		if r := last(); r.runAt != r.publishedAt {
			t.Fatalf("%s: published at %d, runs at %d, want now", name, r.publishedAt, r.runAt)
		}
	}
	publish(t, q, "never", Delay(time.Duration(math.MaxInt64)))
	if r := last(); time.UnixMilli(r.runAt).Before(time.Now().AddDate(290, 0, 0)) {
		t.Fatalf("delayed for ever: runs at %v", time.UnixMilli(r.runAt))
	}
	publish(t, q, "the last counts", Delay(time.Hour), At(time.Now()))
	if r := last(); r.runAt != r.publishedAt {
		t.Fatalf("Delay then At(now): published at %d, runs at %d", r.publishedAt, r.runAt)
	}
	publish(t, q, "the last counts again", At(time.Now()), Delay(time.Hour))
	if r := last(); r.runAt-r.publishedAt < 3600_000 {
		t.Fatalf("At(now) then Delay(1h): published at %d, runs at %d", r.publishedAt, r.runAt)
	}
}

// A key lets one message of the queue in while any row of a message with it
// is there, whatever its state.
func TestDedup(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	keyed := func(key string) []row {
		t.Helper()
		return rowsOf(t, db, defaultTable, "queue = 'jobs' AND dedup_key = ?", key)
	}
	publish(t, q, "first", Dedup("k"))
	publish(t, q, "second", Dedup("k"))
	if rs := keyed("k"); len(rs) != 1 || string(rs[0].body) != "first" {
		t.Fatalf("rows with the key: %+v, want the first only", rs)
	}
	publish(t, newQueue(t, db, "other"), "other queue", Dedup("k"))
	if n := count(t, db, `SELECT count(*) FROM `+view(defaultTable)+` WHERE queue = 'other'`); n != 1 {
		t.Fatalf("the other queue has %d rows with the key, want 1", n)
	}
	if err := q.Publish(t.Context(), []byte("empty key"), Dedup("")); err == nil {
		t.Fatal("Dedup with an empty key: no error")
	}
	// Taken and dead: the key is still taken.
	for _, state := range []int{stateTaken, stateDead} {
		if _, err := db.Exec(`UPDATE `+deliveries+` SET state = ?, run_at = ? WHERE queue = 'jobs'`,
			state, ms(time.Now().Add(time.Hour))); err != nil {
			t.Fatal(err)
		}
		publish(t, q, fmt.Sprint("state ", state), Dedup("k"))
		if rs := keyed("k"); len(rs) != 1 {
			t.Fatalf("with the delivery in state %d: %d with the key", state, len(rs))
		}
	}
	// Once no subscription has the message, the key is kept until keepKey
	// has passed since: deleted with no cleanup, it is free.
	if _, err := db.Exec(`DELETE FROM ` + deliveries + ` WHERE queue = 'jobs'`); err != nil {
		t.Fatal(err)
	}
	publish(t, q, "while the key is kept", Dedup("k"))
	if rs := keyed("k"); len(rs) != 0 {
		t.Fatalf("while the key is kept: %+v", rs)
	}
	if _, err := db.Exec(`UPDATE `+keysTable+` SET freed_at = ? WHERE queue = 'jobs' AND dedup_key = 'k'`,
		ms(time.Now().Add(-24*time.Hour-time.Millisecond))); err != nil {
		t.Fatal(err)
	}
	publish(t, q, "after the key was kept", Dedup("k"))
	if rs := rowsOf(t, db, defaultTable, "queue = 'jobs' AND dedup_key = 'k' AND state = ?", stateWaiting); len(rs) != 1 {
		t.Fatalf("once the key is no longer kept: %+v, want the message waiting", rs)
	}
	if _, err := db.Exec(`DELETE FROM ` + keysTable); err != nil {
		t.Fatal(err)
	}
	// A message deleted by a program's own SQL frees its key, kept as by
	// the queue.
	if _, err := db.Exec(`DELETE FROM ` + defaultTable + ` WHERE dedup_key = 'k' AND queue = 'jobs'`); err != nil {
		t.Fatal(err)
	}
	if _, ok := freedAt(t, db, "jobs", "k"); !ok {
		t.Fatal("a message deleted by SQL of the program did not keep its key")
	}
	if _, err := db.Exec(`DELETE FROM ` + keysTable); err != nil {
		t.Fatal(err)
	}
	publish(t, q, "again", Dedup("k"))
	if rs := keyed("k"); len(rs) != 1 || string(rs[0].body) != "again" {
		t.Fatalf("once the row is gone: %+v", rs)
	}
	if n := count(t, db, `SELECT count(*) FROM `+view(defaultTable)+` WHERE queue = 'jobs'`); n != 1 {
		t.Fatalf("%d rows in jobs, want 1", n)
	}

	// In a transaction: the second is left out, and a key of a transaction
	// rolled back is free.
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, body := range []string{"in tx", "in tx again"} {
		if err := q.PublishTx(t.Context(), tx, []byte(body), Dedup("t")); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if rs := keyed("t"); len(rs) != 1 || string(rs[0].body) != "in tx" {
		t.Fatalf("rows with the key of the transaction: %+v", rs)
	}
	tx, err = db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := q.PublishTx(t.Context(), tx, []byte("rolled back"), Dedup("r")); err != nil {
		t.Fatal(err)
	}
	tx.Rollback()
	publish(t, q, "after the rollback", Dedup("r"))
	if rs := keyed("r"); len(rs) != 1 || string(rs[0].body) != "after the rollback" {
		t.Fatalf("rows with the key rolled back: %+v", rs)
	}
}

// A key that stops being kept while Publish waits for the write lock is
// free when Publish writes: Publish reads the time as its write runs.
func TestDedupFreeAtWrite(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	freeKey(t, db, "jobs", "k", time.Now().Add(-24*time.Hour+200*time.Millisecond))
	holdLock(t, db, 400*time.Millisecond)
	publish(t, q, "again", Dedup("k"))
	if rs := rowsOf(t, db, defaultTable, "state = ?", stateWaiting); len(rs) != 1 {
		t.Fatalf("waiting: %+v, want the message, published once its key was free", rs)
	}
}

// With named subscriptions the key is the queue's, not each subscription's:
// while one subscription has a row with it, no subscription gets the
// message again.
func TestDedupSubscriptions(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "orders")
	subscribe(t, q, "a", "b", "c")
	keyed := func() []row { return rowsOf(t, db, defaultTable, "dedup_key = 'k'") }
	publish(t, q, "x", Dedup("k"))
	publish(t, q, "x again", Dedup("k"))
	if rs := keyed(); len(rs) != 3 {
		t.Fatalf("%d rows with the key, want one for each subscription", len(rs))
	}
	if _, err := db.Exec(`DELETE FROM ` + deliveries + ` WHERE sub IN ('a', 'b')`); err != nil {
		t.Fatal(err)
	}
	publish(t, q, "while c has it", Dedup("k"))
	if rs := keyed(); len(rs) != 1 || rs[0].sub != "c" {
		t.Fatalf("rows with the key: %+v, want c's only", rs)
	}
	// c done too: the key is kept, then no more.
	if _, err := db.Exec(`DELETE FROM ` + deliveries); err != nil {
		t.Fatal(err)
	}
	publish(t, q, "kept", Dedup("k"))
	if rs := keyed(); len(rs) != 0 {
		t.Fatalf("rows with the key while it is kept: %+v", rs)
	}
	if _, err := db.Exec(`DELETE FROM ` + keysTable); err != nil {
		t.Fatal(err)
	}
	publish(t, q, "free", Dedup("k"))
	if rs := keyed(); len(rs) != 3 || string(rs[0].body) != "free" {
		t.Fatalf("rows with the key once it is free: %+v", rs)
	}
}

// Many goroutines that publish one key at once put in one message, and each
// gets nil.
func TestDedupConcurrent(t *testing.T) {
	db := openDB(t)
	db.SetMaxOpenConns(64)
	q := newQueue(t, db, "jobs")
	b := newQueue(t, db, "broadcast")
	subscribe(t, b, "x", "y")
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			for _, p := range []*Queue{q, b} {
				if err := p.Publish(context.Background(), []byte(fmt.Sprint(i)), Dedup("same")); err != nil {
					t.Error(err)
				}
				if err := p.Publish(context.Background(), []byte(fmt.Sprint(i)), Dedup(fmt.Sprint("own ", i))); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	for _, c := range []struct {
		queue, key string
		want       int
	}{
		{"jobs", "dedup_key = 'same'", 1},
		{"broadcast", "dedup_key = 'same'", 2},
		{"jobs", "dedup_key LIKE 'own %'", 64},
		{"broadcast", "dedup_key LIKE 'own %'", 128},
	} {
		if n := count(t, db, `SELECT count(*) FROM `+view(defaultTable)+` WHERE queue = ? AND `+c.key, c.queue); n != c.want {
			t.Errorf("%s, %s: %d rows, want %d", c.queue, c.key, n, c.want)
		}
	}
}

// A body of 1 MiB goes in, and one a byte longer is refused with an error
// that says where large data goes.
func TestBodyLimit(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	subscribe(t, q, "a", "b")
	ctx := t.Context()
	body := bytes.Repeat([]byte{7}, 1<<20)
	if err := q.Publish(ctx, body); err != nil {
		t.Fatalf("1 MiB: %v", err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := q.PublishTx(ctx, tx, body); err != nil {
		t.Fatalf("1 MiB in a transaction: %v", err)
	}
	big := append(body, 7)
	for name, err := range map[string]error{
		"Publish":   q.Publish(ctx, big),
		"PublishTx": q.PublishTx(ctx, tx, big),
	} {
		if err == nil {
			t.Fatalf("%s of 1 MiB and a byte: no error", name)
		}
		for _, s := range []string{"1 MiB", "table of your own", "PublishTx", "ID"} {
			if !strings.Contains(err.Error(), s) {
				t.Errorf("%s of 1 MiB and a byte: %q does not say %q", name, err, s)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	rs := rowsOf(t, db, defaultTable, "1")
	if len(rs) != 4 {
		t.Fatalf("%d rows, want 4", len(rs))
	}
	for _, r := range rs {
		if !bytes.Equal(r.body, body) {
			t.Fatalf("a body of %d bytes, want 1 MiB", len(r.body))
		}
	}
	// With a key, the statement reads the table it writes, and SQLite puts
	// the rows aside before it writes them: 8 MiB here, more than SQLite
	// keeps in memory for that.
	wide := newQueue(t, db, "wide")
	subscribe(t, wide, names("s", 8)...)
	start := time.Now()
	if err := wide.Publish(ctx, body, Dedup("k")); err != nil {
		t.Fatalf("1 MiB with a key to 8 subscriptions: %v", err)
	}
	t.Logf("1 MiB with a key to 8 subscriptions in %v", time.Since(start))
	if n := count(t, db, `SELECT count(*) FROM `+view(defaultTable)+` WHERE queue = 'wide' AND length(body) = ?`, 1<<20); n != 8 {
		t.Fatalf("%d rows of 1 MiB, want 8", n)
	}
}

// A temporary table with the name of a table of the queue, on the
// connection a message is published with, does not get the message or its
// deliveries, nor does it give the subscriptions or a key kept: the queue
// is in the database file.
func TestTempTable(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	c, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, s := range []string{
		`CREATE TEMP TABLE ` + defaultTable + ` (id INTEGER PRIMARY KEY AUTOINCREMENT, queue, run_at, body,
			dedup_key, key_freed DEFAULT 0, nonce, published_at)`,
		`CREATE TEMP TABLE ` + deliveries + ` (msg, sub, queue, state, run_at, attempt, token, error, dead_at, dead_attempt)`,
		`CREATE TEMP TABLE ` + keysTable + ` (queue, dedup_key, freed_at)`,
		`INSERT INTO temp.` + keysTable + ` VALUES ('jobs', 'k', 9e15)`,
		`CREATE TEMP TABLE ` + defaultTable + `_subs (queue, sub, declared_at)`,
		`INSERT INTO temp.` + defaultTable + `_subs VALUES ('jobs', 'shadow', 0)`,
	} {
		if _, err := c.ExecContext(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := c.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := q.PublishTx(t.Context(), tx, []byte("x"), Dedup("k")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if rs := rowsOf(t, db, "main."+defaultTable, "1"); len(rs) != 1 || rs[0].sub != "" {
		t.Fatalf("the rows of the file: %+v, want one of the default subscription", rs)
	}
	var n int
	if err := c.QueryRowContext(t.Context(), `SELECT count(*) FROM temp.`+defaultTable).Scan(&n); err != nil || n != 0 {
		t.Fatalf("the temporary table has %d rows, %v", n, err)
	}
	if err := c.QueryRowContext(t.Context(), `SELECT count(*) FROM temp.`+deliveries).Scan(&n); err != nil || n != 0 {
		t.Fatalf("the temporary table of deliveries has %d rows, %v", n, err)
	}
}

// Group commit rolls a batch back when the context of one of its callers
// ends as its statement runs, and gives the other statements of the batch
// SQLITE_ABORT_ROLLBACK. Publish runs its statement again then: it does not
// fail because another caller left.
func TestOthersLeave(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	if _, err := db.Exec(`CREATE TABLE other (x)`); err != nil {
		t.Fatal(err)
	}
	const publishers, each = 8, 40
	stop := make(chan struct{})
	var leavers, wg sync.WaitGroup
	var cut atomic.Int64
	for i := range 4 {
		leavers.Go(func() {
			for j := 0; ; j++ {
				select {
				case <-stop:
					return
				default:
				}
				// A write that takes longer than its caller waits.
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(1+(i+j)%3)*time.Millisecond)
				_, err := db.ExecContext(ctx, `WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 200000)
					INSERT INTO other SELECT x FROM c`)
				cancel()
				// On a busy machine the timer can come after the write
				// has ended.
				if err != nil {
					cut.Add(1)
				}
			}
		})
	}
	for range publishers {
		wg.Go(func() {
			for range each {
				if err := q.Publish(context.Background(), []byte("x")); err != nil {
					t.Errorf("Publish: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
	close(stop)
	leavers.Wait()
	if cut.Load() == 0 {
		t.Fatal("no write was cut short: the test tried nothing")
	}
	if n := count(t, db, `SELECT count(*) FROM `+view(defaultTable)); n != publishers*each && !t.Failed() {
		t.Fatalf("%d messages, want %d", n, publishers*each)
	}
}
