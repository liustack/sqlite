// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"
)

// loggedOf gives, for each message of queue, by ID, whether it is logged
// and its nonce.
func loggedOf(t *testing.T, db *sql.DB, queue string) map[int64][2]int64 {
	t.Helper()
	rs, err := db.Query(`SELECT id, logged, nonce FROM main.`+defaultTable+` WHERE queue = ?`, queue)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	out := map[int64][2]int64{}
	for rs.Next() {
		var id, logged, nonce int64
		if err := rs.Scan(&id, &logged, &nonce); err != nil {
			t.Fatal(err)
		}
		out[id] = [2]int64{logged, nonce}
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// A message is logged, kept in the index a reader by position reads and
// given a nonce, only when its queue keeps messages or has no default
// subscription: a plain queue pays for neither. Whoever writes the
// message, the trigger decides.
func TestLogged(t *testing.T) {
	db := openDB(t)
	plain := newQueue(t, db, "plain")
	sys := newQueue(t, db, "sys")
	kept := newQueue(t, db, "kept")
	for _, s := range []string{
		`UPDATE ` + defaultTable + `_queues SET no_default = 1 WHERE queue = 'sys'`,
		`UPDATE ` + defaultTable + `_queues SET retain = 60000 WHERE queue = 'kept'`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []*Queue{plain, sys, kept} {
		publish(t, q, "x")
		publish(t, q, "y", Dedup("k"))
		if _, err := db.Exec(`INSERT INTO `+defaultTable+` (queue, body, published_at, run_at) VALUES (?, x'00', 0, 0)`, q.name); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]int64{"plain": 0, "sys": 1, "kept": 1} {
		got := loggedOf(t, db, name)
		if len(got) != 3 {
			t.Fatalf("queue %s has %d messages, want 3", name, len(got))
		}
		nonces := map[int64]bool{}
		for id, m := range got {
			if m[0] != want {
				t.Errorf("message %d of queue %s: logged %d, want %d", id, name, m[0], want)
			}
			if want == 0 && m[1] != 0 {
				t.Errorf("message %d of plain queue %s has nonce %d", id, name, m[1])
			}
			nonces[m[1]] = true
		}
		if want == 1 && len(nonces) != 3 {
			t.Errorf("the messages of queue %s have nonces %v, want three of random()", name, got)
		}
	}
	if n := count(t, db, `SELECT count(*) FROM main.`+defaultTable+` INDEXED BY `+defaultTable+`_log WHERE logged AND queue IN ('plain', 'sys', 'kept')`); n != 6 {
		t.Fatalf("%s_log has %d messages, want the 6 logged", defaultTable, n)
	}
}

// queueRow gives retain, trimmed_to and trim_from of queue as the table of
// queues has them.
func queueRow(t *testing.T, db *sql.DB, queue string) (retain, trimmedTo, trimFrom int64) {
	t.Helper()
	if err := db.QueryRow(`SELECT retain, trimmed_to, trim_from FROM `+defaultTable+`_queues WHERE queue = ?`, queue).
		Scan(&retain, &trimmedTo, &trimFrom); err != nil {
		t.Fatal(err)
	}
	return
}

// seqOf gives the largest ID the table of messages ever gave.
func seqOf(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	return int64(count(t, db, `SELECT coalesce((SELECT seq FROM sqlite_sequence WHERE name = ?), 0)`, defaultTable))
}

// handleAll consumes the messages of q until none is left to take.
func handleAll(t *testing.T, q subscriber, n int) {
	t.Helper()
	got := make(chan struct{}, n)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- q.Consume(ctx, func(context.Context, *Message) error {
			got <- struct{}{}
			return nil
		})
	}()
	for range n {
		recv(t, got, "a message")
	}
	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// Retain keeps a message after every subscription handled it, logged for
// readers by position. A queue that does not keep messages deletes it as
// it is handled.
func TestRetainKeeps(t *testing.T) {
	db := openDB(t)
	kept := newQueue(t, db, "kept", Retain(time.Hour))
	plain := newQueue(t, db, "plain")
	for _, q := range []*Queue{kept, plain} {
		publish(t, q, "a")
		publish(t, q, "b", Dedup("k"))
		handleAll(t, q, 2)
		if !empty(t, q) {
			t.Fatalf("queue %s has messages to handle", q.name)
		}
	}
	if got := loggedOf(t, db, "kept"); len(got) != 2 {
		t.Fatalf("the queue that keeps messages has %v after they were handled, want both", got)
	}
	if got := loggedOf(t, db, "plain"); len(got) != 0 {
		t.Fatalf("the plain queue has %v after they were handled", got)
	}
	// The key of a message kept is free once it is handled, as in any queue.
	if err := kept.Publish(t.Context(), []byte("again"), Dedup("k")); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT count(*) FROM `+keysTable+` WHERE queue = 'kept' AND dedup_key = 'k'`); n != 1 {
		t.Fatalf("the key of the message kept is not kept in %s", keysTable)
	}
}

// Retain sets how long the queue keeps messages in the database, for every
// process: a New without it leaves it as it is, and Retain(0) stops it.
// Turning it on moves trimmed_to to the last ID given, in the same
// statement: a message published before is not logged, and a reader by
// position must never take its absence for a gap. Turning it off keeps
// trimmed_to, and on again moves it again.
func TestRetainSetting(t *testing.T) {
	db := openDB(t)
	plain := newQueue(t, db, "jobs")
	other := newQueue(t, db, "other")
	publish(t, plain, "before")
	publish(t, other, "other")
	if r, to, _ := queueRow(t, db, "jobs"); r != 0 || to != 0 {
		t.Fatalf("a new queue: retain %d, trimmed_to %d", r, to)
	}
	seq := seqOf(t, db)
	newQueue(t, db, "jobs", Retain(time.Minute))
	if r, to, _ := queueRow(t, db, "jobs"); r != 60000 || to != seq {
		t.Fatalf("Retain(time.Minute): retain %d, trimmed_to %d, want 60000 and %d", r, to, seq)
	}
	publish(t, plain, "after")
	newQueue(t, db, "jobs")
	if r, to, _ := queueRow(t, db, "jobs"); r != 60000 || to != seq {
		t.Fatalf("a New without Retain changed it: retain %d, trimmed_to %d", r, to)
	}
	newQueue(t, db, "jobs", Retain(2*time.Minute))
	if r, to, _ := queueRow(t, db, "jobs"); r != 120000 || to != seq {
		t.Fatalf("another Retain: retain %d, trimmed_to %d, want 120000 and %d", r, to, seq)
	}
	newQueue(t, db, "jobs", Retain(0))
	if r, to, _ := queueRow(t, db, "jobs"); r != 0 || to != seq {
		t.Fatalf("Retain(0): retain %d, trimmed_to %d, want 0 and %d", r, to, seq)
	}
	publish(t, plain, "off")
	seq = seqOf(t, db)
	newQueue(t, db, "jobs", Retain(time.Minute))
	if r, to, _ := queueRow(t, db, "jobs"); r != 60000 || to != seq {
		t.Fatalf("Retain again: retain %d, trimmed_to %d, want 60000 and %d", r, to, seq)
	}
	// A new queue made with Retain starts at the last ID given.
	newQueue(t, db, "fresh", Retain(time.Minute))
	if r, to, _ := queueRow(t, db, "fresh"); r != 60000 || to != seq {
		t.Fatalf("a new queue with Retain: retain %d, trimmed_to %d, want 60000 and %d", r, to, seq)
	}
	for _, d := range []time.Duration{-time.Second} {
		if _, err := New(t.Context(), db, "jobs", Retain(d)); err == nil {
			t.Errorf("Retain(%v) is taken", d)
		}
	}
	// Kept to the millisecond, never shorter than asked.
	newQueue(t, db, "tiny", Retain(time.Microsecond))
	if r, _, _ := queueRow(t, db, "tiny"); r != 1 {
		t.Fatalf("Retain(time.Microsecond): retain %d ms, want 1", r)
	}
	got := loggedOf(t, db, "jobs")
	var logged []int64
	for _, m := range got {
		logged = append(logged, m[0])
	}
	slices.Sort(logged)
	if !slices.Equal(logged, []int64{0, 0, 1}) {
		t.Fatalf("the messages of jobs: %v, want the one published while it kept messages logged", got)
	}
}

// messageIDs gives the IDs of the messages of queue, in order.
func messageIDs(t *testing.T, db *sql.DB, queue string) []int64 {
	t.Helper()
	var out []int64
	for id := range loggedOf(t, db, queue) {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// pastRetain waits until d passed, and a little more, so that the marks
// written before are past d.
func pastRetain(d time.Duration) { time.Sleep(d + d/2) }

// The cleanup deletes a message kept once handled after its retain, in the
// first round after that, but keeps the newest of those it may delete
// until a newer one may go too. A message a subscription still has to
// handle is not deleted, and once handled after cleanup passed it, it is
// deleted at once.
func TestRetainDeletes(t *testing.T) {
	const d = 200 * time.Millisecond
	db := openDB(t)
	q := newQueue(t, db, "kept", Retain(d))
	s, err := q.Subscribe(t.Context(), "slow")
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{"1", "2", "3"} {
		publish(t, q, b)
	}
	all := messageIDs(t, db, "kept")
	// The first message stays with the subscription slow, the others are
	// handled.
	if _, err := db.Exec(`DELETE FROM `+deliveries+` WHERE queue = 'kept' AND msg <> ?`, all[0]); err != nil {
		t.Fatal(err)
	}
	clean(t, q)
	if got := messageIDs(t, db, "kept"); !slices.Equal(got, all) {
		t.Fatalf("a round before their retain passed left %v, want %v", got, all)
	}
	pastRetain(d)
	clean(t, q)
	if got := messageIDs(t, db, "kept"); !slices.Equal(got, []int64{all[0], all[2]}) {
		t.Fatalf("a round after their retain passed left %v, want %v: the one slow has, and the newest", got, []int64{all[0], all[2]})
	}
	if _, _, from := queueRow(t, db, "kept"); from != all[2] {
		t.Fatalf("trim_from %d, want the newest kept, %d", from, all[2])
	}
	// Handled once cleanup passed it, the message of slow goes at once.
	handleAll(t, s, 1)
	if got := messageIDs(t, db, "kept"); !slices.Equal(got, all[2:]) {
		t.Fatalf("once slow handled its message: %v, want %v", got, all[2:])
	}
	publish(t, q, "4")
	handleAll(t, s, 1)
	clean(t, q)
	pastRetain(d)
	clean(t, q)
	if got := messageIDs(t, db, "kept"); len(got) != 1 || got[0] <= all[2] {
		t.Fatalf("after the fourth passed its retain: %v, want it alone", got)
	}
}

// A message is kept from when it was committed: a transaction that
// published while it ran longer than the retain does not have its
// messages deleted as it commits, also by a round of cleanup that waited
// for it.
func TestRetainFromCommit(t *testing.T) {
	// Long enough that the handling and the round right after the commit
	// take less, also on a slow machine.
	const d = time.Second
	db := openDB(t)
	q := newQueue(t, db, "kept", Retain(d))
	clean(t, q)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, b := range []string{"1", "2"} {
		if err := q.PublishTx(t.Context(), tx, []byte(b)); err != nil {
			t.Fatal(err)
		}
	}
	// A round that waits for the write lock of the transaction, longer
	// than the retain: the time of its mark is when it got the lock.
	waited := make(chan error, 1)
	go func() { waited <- q.clean(context.Background()) }()
	pastRetain(d)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-waited; err != nil {
		t.Fatal(err)
	}
	handleAll(t, q, 2)
	clean(t, q)
	if got := messageIDs(t, db, "kept"); len(got) != 2 {
		t.Fatalf("right after the commit, cleanup left %v, want both: they were published over their retain ago, but committed now", got)
	}
	pastRetain(d)
	clean(t, q)
	if got := messageIDs(t, db, "kept"); len(got) != 1 {
		t.Fatalf("once past their retain from the commit: %v, want the newest", got)
	}
}

// Retain(0) stops keeping messages, and the cleanup deletes those kept. A
// queue that keeps messages again keeps those it kept before until their
// retain passes, and then deletes them: none is left for ever.
func TestRetainOffAndOn(t *testing.T) {
	const d = 200 * time.Millisecond
	db := openDB(t)
	q := newQueue(t, db, "kept", Retain(d))
	publish(t, q, "1")
	handleAll(t, q, 1)
	newQueue(t, db, "kept", Retain(0))
	clean(t, q)
	if got := messageIDs(t, db, "kept"); len(got) != 0 {
		t.Fatalf("after Retain(0), cleanup left %v", got)
	}

	publish(t, q, "plain")
	handleAll(t, q, 1)
	newQueue(t, db, "kept", Retain(d))
	publish(t, q, "2")
	handleAll(t, q, 1)
	old := messageIDs(t, db, "kept")
	// Off and on again before any round: the message kept before stays
	// logged, below the ID trimmed_to moved to.
	newQueue(t, db, "kept", Retain(0))
	publish(t, q, "plain again")
	handleAll(t, q, 1)
	newQueue(t, db, "kept", Retain(d))
	if got := messageIDs(t, db, "kept"); !slices.Equal(got, old) {
		t.Fatalf("the queue has %v, want %v: only the message kept, not those published while it kept none", got, old)
	}
	publish(t, q, "3")
	publish(t, q, "4")
	handleAll(t, q, 2)
	clean(t, q)
	pastRetain(d)
	clean(t, q)
	if got := messageIDs(t, db, "kept"); len(got) != 1 || got[0] == old[0] {
		t.Fatalf("after their retain passed: %v, want the newest only, not %d kept before", got, old[0])
	}
}

// Cleanup that deletes messages a queue kept moves trimmed_to to the
// largest ID it deleted, as any delete of a logged message of a queue that
// keeps messages does (_gone): a reader by position then knows they are
// gone.
func TestRetainTrimmedTo(t *testing.T) {
	const d = 100 * time.Millisecond
	db := openDB(t)
	q := newQueue(t, db, "kept", Retain(d))
	for _, b := range []string{"1", "2", "3"} {
		publish(t, q, b)
	}
	handleAll(t, q, 3)
	ids := messageIDs(t, db, "kept")
	clean(t, q)
	pastRetain(d)
	clean(t, q)
	if got := messageIDs(t, db, "kept"); !slices.Equal(got, ids[2:]) {
		t.Fatalf("cleanup left %v, want %v", got, ids[2:])
	}
	if _, to, _ := queueRow(t, db, "kept"); to != ids[1] {
		t.Fatalf("trimmed_to %d after cleanup deleted %v, want %d", to, ids[:2], ids[1])
	}
}

// A message published while its queue kept none is not logged, and is not
// kept once handled after the queue began to keep messages: cleanup finds
// the messages it keeps in _log only, and would never delete it.
func TestRetainNotLogged(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "before")
	newQueue(t, db, "jobs", Retain(time.Hour))
	handleAll(t, q, 1)
	if got := messageIDs(t, db, "jobs"); len(got) != 0 {
		t.Fatalf("a message not logged is kept once handled: %v", got)
	}
}

// A batch of a round that read the retain of the queue before a New
// changed it deletes nothing: the next round goes by the new retain.
func TestRetainChangedInRound(t *testing.T) {
	db := openDB(t)
	// The queue keeps them an hour from the start, so that no round of
	// cleanup deletes one before the batch below.
	q := newQueue(t, db, "kept", Retain(time.Hour))
	for _, b := range []string{"1", "2", "3"} {
		publish(t, q, b)
	}
	handleAll(t, q, 3)
	ids := messageIDs(t, db, "kept")
	if len(ids) != 3 {
		t.Fatalf("kept %v, want 3 messages", ids)
	}
	// A round that read retain 1 ms, before a New raised it to an hour,
	// found the anchor and runs a batch.
	if _, err := q.trimBatch(t.Context(), q.trimSQL(), 1, ids[2]); err != nil {
		t.Fatal(err)
	}
	if got := messageIDs(t, db, "kept"); !slices.Equal(got, ids) {
		t.Fatalf("a batch of the old retain deleted what the new one keeps: left %v, want %v", got, ids)
	}
}

// A mark is written after every write that took an ID up to its seq has
// committed, also when writes of other callers wait for the write lock
// with it. Group commit would run it in one transaction after those
// writes and before others, and commit them all once the last ran: the
// messages would be committed after the at of the mark, and deleted that
// much before their retain passed. Here a statement that waits in block()
// after the mark holds the commit of such a batch back.
func TestMarkAfterCommit(t *testing.T) {
	db, b := blockingDB(t)
	q := newQueue(t, db, "kept", Retain(time.Hour))
	if _, err := db.Exec(`CREATE TABLE slow (x)`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	errs := make(chan error, 3)
	go func() { errs <- q.Publish(context.Background(), []byte("m")) }()
	time.Sleep(50 * time.Millisecond)
	go func() { errs <- q.writeMark(context.Background(), q.trimSQL()) }()
	time.Sleep(50 * time.Millisecond)
	go func() {
		_, err := db.Exec(`INSERT INTO slow VALUES (block())`)
		errs <- err
	}()
	time.Sleep(50 * time.Millisecond)
	committed := make(chan error, 1)
	go func() { committed <- tx.Commit() }()
	recv(t, b.in, "the statement after the mark runs block()")
	time.Sleep(200 * time.Millisecond)
	released := time.Now().UnixMilli()
	close(b.release)
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	id := messageIDs(t, db, "kept")[0]
	var at int64
	if err := db.QueryRow(`SELECT at FROM `+defaultTable+`_marks WHERE seq >= ? ORDER BY at LIMIT 1`, id).Scan(&at); err != nil {
		t.Fatal(err)
	}
	if at < released {
		t.Fatalf("the mark that has message %d is at %d, %d ms before the write that published it could commit", id, at, released-at)
	}
}
