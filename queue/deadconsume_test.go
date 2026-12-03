// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// deadRow is what a row has of the dead messages.
type deadRow struct {
	state, attempt, deadAttempt int
	runAt                       int64
	deadAt                      sql.NullInt64
	err                         string
}

func deadRowOf(t *testing.T, db *sql.DB, id int64) deadRow {
	t.Helper()
	var r deadRow
	if err := db.QueryRow(`SELECT state, attempt, dead_attempt, run_at, dead_at, coalesce(error, '') FROM `+defaultTable+` WHERE id = ?`, id).
		Scan(&r.state, &r.attempt, &r.deadAttempt, &r.runAt, &r.deadAt, &r.err); err != nil {
		t.Fatal(err)
	}
	return r
}

// holdDead makes the dead message id held for a Consume of the dead
// messages until runAt, taken deadAttempt times.
func holdDead(t *testing.T, db *sql.DB, id int64, deadAttempt int, runAt time.Time) {
	t.Helper()
	if _, err := db.Exec(`UPDATE `+defaultTable+` SET state = 4, dead_attempt = ?, run_at = ? WHERE id = ?`, deadAttempt, ms(runAt), id); err != nil {
		t.Fatal(err)
	}
}

// Consume with Dead hands the dead messages of the subscription to h, the
// oldest first, and not the live ones. A dead message handled is deleted:
// one with a key is kept for it, as a message handled.
func TestConsumeDead(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	now := time.Now()
	plain := insertDead(t, db, "jobs", "", now.Add(-time.Hour), "plain", "")
	keyed := insertDead(t, db, "jobs", "", now.Add(-time.Minute), "keyed", "k")
	publish(t, q, "live")
	got := make(chan Message, 3)
	r := consume(t, q, func(ctx context.Context, m *Message) error {
		got <- *m
		return nil
	}, Dead(), Workers(1))
	for _, want := range []int64{plain, keyed} {
		if m := recv(t, got, "a dead message is handled"); m.ID != want || m.Attempt != 1 {
			t.Fatalf("handled %+v, want message %d at attempt 1", m, want)
		}
	}
	eventually(t, 5*time.Second, "the results are written", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE dead_at IS NOT NULL`) == 0
	})
	if err := r.stop(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-got:
		t.Fatalf("handled %+v too", m)
	default:
	}
	gone(t, db, plain)
	kept(t, db, time.Now().Add(24*time.Hour), keyed)
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = 0 AND attempt = 0`); n != 1 {
		t.Fatalf("%d live messages not taken, want 1", n)
	}
	publish(t, q, "again", Dedup("k"))
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE dedup_key = 'k'`); n != 1 {
		t.Fatalf("%d rows with the key, want it kept", n)
	}
}

// A handler of dead messages that fails gets the message again after the
// backoff, its takes counted apart from those before it died. Once they
// run out, or the handler returns NoRetry, the message is given up: it
// stays dead and listed, and is not handed out again. Its error stays why
// it died: the errors of the handler of dead messages go to the Logger
// only. Requeue makes it live with its takes from 0.
func TestConsumeDeadRetry(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	now := time.Now()
	deadAt := now.Add(-time.Hour)
	failing := insertDead(t, db, "jobs", "", deadAt, "failing", "")
	bad := insertDead(t, db, "jobs", "", deadAt, "bad", "")
	var mu sync.Mutex
	attempts := map[int64][]int{}
	rs := &reports{}
	r := consume(t, q, func(ctx context.Context, m *Message) error {
		mu.Lock()
		attempts[m.ID] = append(attempts[m.ID], m.Attempt)
		mu.Unlock()
		if m.ID == bad {
			return NoRetry(errors.New("bad"))
		}
		return fmt.Errorf("boom %d", m.Attempt)
	}, Dead(), MaxAttempts(3), rs.option(), timed(func(t *timing) { t.backoff = func(int) time.Duration { return 10 * time.Millisecond } }))
	eventually(t, 5*time.Second, "both are given up", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = 3 AND run_at = ?`, int64(never)) == 2
	})
	time.Sleep(100 * time.Millisecond)
	if err := r.stop(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if !slices.Equal(attempts[failing], []int{1, 2, 3}) || !slices.Equal(attempts[bad], []int{1}) {
		t.Fatalf("attempts %v, want 1, 2, 3 for %d and 1 for %d", attempts, failing, bad)
	}
	mu.Unlock()
	for id, want := range map[int64]deadRow{
		failing: {state: stateDead, attempt: 20, deadAttempt: 3},
		bad:     {state: stateDead, attempt: 20, deadAttempt: 1},
	} {
		want.runAt, want.deadAt, want.err = never, sql.NullInt64{Int64: ms(deadAt), Valid: true}, "failed"
		if r := deadRowOf(t, db, id); r != want {
			t.Errorf("message %d given up: %+v, want %+v", id, r, want)
		}
	}
	list, err := q.Dead(t.Context(), 10)
	if err != nil || fmt.Sprint(idsOf(list)) != fmt.Sprint([]int64{failing, bad}) {
		t.Fatalf("Dead: %v, %v, want both listed", idsOf(list), err)
	}
	for _, m := range list {
		if m.Error != "failed" {
			t.Errorf("Dead lists message %d with error %q, want why it died", m.ID, m.Error)
		}
	}
	got := rs.lines()
	slices.Sort(got)
	want := []string{
		fmt.Sprintf(`dead queue=jobs sub= id=%d attempt=1 error="bad"`, bad),
		fmt.Sprintf(`dead queue=jobs sub= id=%d attempt=3 error="boom 3"`, failing),
		fmt.Sprintf(`failed queue=jobs sub= id=%d attempt=1 error="boom 1"`, failing),
		fmt.Sprintf(`failed queue=jobs sub= id=%d attempt=2 error="boom 2"`, failing),
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("the records:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	if n, err := q.Requeue(t.Context(), failing); err != nil || n != 1 {
		t.Fatalf("changed %d, want 1: %v", n, err)
	}
	if r := deadRowOf(t, db, failing); r.state != stateWaiting || r.attempt != 0 || r.deadAttempt != 0 || r.deadAt.Valid {
		t.Fatalf("requeued: %+v, want it waiting with no takes", r)
	}
}

// A dead message whose hold ended before it had a result is taken again,
// and the take counts. One taken MaxAttempts times is given up, without
// going to a handler. Each keeps why it died as its error.
func TestConsumeDeadHoldEnded(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	now := time.Now()
	ended := insertDead(t, db, "jobs", "", now.Add(-time.Hour), "ended", "")
	last := insertDead(t, db, "jobs", "", now.Add(-time.Hour), "last", "")
	holdDead(t, db, ended, 1, now.Add(-time.Millisecond))
	holdDead(t, db, last, 3, now.Add(-time.Millisecond))
	got := make(chan Message, 2)
	rs := &reports{}
	consume(t, q, func(ctx context.Context, m *Message) error {
		got <- *m
		return nil
	}, Dead(), MaxAttempts(3), rs.option())
	if m := recv(t, got, "the message whose hold ended is handled"); m.ID != ended || m.Attempt != 2 || m.Error != "failed" {
		t.Fatalf("handled %+v, want message %d at attempt 2 with why it died", m, ended)
	}
	eventually(t, 5*time.Second, "the message handled is deleted", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE id = ?`, ended) == 0
	})
	if r := deadRowOf(t, db, last); r.state != stateDead || r.deadAttempt != 3 || r.runAt != never || r.err != "failed" {
		t.Fatalf("the message taken for the last time: %+v, want it given up with why it died", r)
	}
	want := fmt.Sprintf(`dead queue=jobs sub= id=%d attempt=3 error=%q`, last, deadTakenOut)
	if l := rs.lines(); len(l) != 1 || l[0] != want {
		t.Fatalf("records: %q, want %q", l, want)
	}
	select {
	case m := <-got:
		t.Fatalf("handled %+v too", m)
	case <-time.After(100 * time.Millisecond):
	}
}

// A Consume of the dead messages that stops while its take runs gives back
// what it took, and logs none of it as given up: the message is handed out
// again, its take not counted. One the take gave up is logged.
func TestConsumeDeadStopGivesBack(t *testing.T) {
	db, b := blockingDB(t)
	q := newQueue(t, db, "jobs")
	now := time.Now()
	back := insertDead(t, db, "jobs", "", now.Add(-time.Hour), "back", "")
	last := insertDead(t, db, "jobs", "", now.Add(-time.Hour), "last", "")
	holdDead(t, db, last, 3, now.Add(-time.Millisecond))
	if _, err := db.Exec(`CREATE TRIGGER taking AFTER UPDATE ON ` + defaultTable + `
		WHEN OLD.state = 3 AND NEW.state = 4 BEGIN SELECT block(); END`); err != nil {
		t.Fatal(err)
	}
	rs := &reports{}
	r := consume(t, q, func(context.Context, *Message) error {
		t.Error("a message was handled after Consume stopped")
		return nil
	}, Dead(), MaxAttempts(3), rs.option())
	recv(t, b.in, "the take runs")
	r.cancel()
	close(b.release)
	if err := r.wait(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if r := deadRowOf(t, db, back); r.state != stateDead || r.deadAttempt != 0 || r.runAt == never {
		t.Fatalf("the message taken as Consume stopped: %+v, want it dead again, its take not counted", r)
	}
	if r := deadRowOf(t, db, last); r.state != stateDead || r.runAt != never {
		t.Fatalf("the message taken for the last time: %+v, want it given up", r)
	}
	want := fmt.Sprintf(`dead queue=jobs sub= id=%d attempt=3 error=%q`, last, deadTakenOut)
	if l := rs.lines(); len(l) != 1 || l[0] != want {
		t.Fatalf("records: %q, want only %q", l, want)
	}
}

// RetryIn gives a dead message back until then, and the take does not
// count. At shutdown, a handler cancelled gives its message back at once.
func TestConsumeDeadRetryIn(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	id := insertDead(t, db, "jobs", "", time.Now().Add(-time.Hour), "x", "")
	type call struct {
		attempt int
		at      time.Time
	}
	calls := make(chan call, 3)
	var n atomic.Int32
	r := consume(t, q, func(ctx context.Context, m *Message) error {
		calls <- call{m.Attempt, time.Now()}
		if n.Add(1) == 1 {
			return RetryIn(300 * time.Millisecond)
		}
		<-ctx.Done()
		return ctx.Err()
	}, Dead(), timed(func(t *timing) { t.shutdown = 0 }))
	first := recv(t, calls, "the first call")
	second := recv(t, calls, "the second call")
	if first.attempt != 1 || second.attempt != 1 {
		t.Fatalf("attempts %d and %d, want 1 and 1", first.attempt, second.attempt)
	}
	if d := second.at.Sub(first.at); d < 300*time.Millisecond || d > 800*time.Millisecond {
		t.Fatalf("the second call came %v after the first, want 300ms", d)
	}
	if err := r.stop(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if r := deadRowOf(t, db, id); r.state != stateDead || r.deadAttempt != 0 || r.runAt > ms(time.Now()) {
		t.Fatalf("given back at shutdown: %+v, want it dead and due, with no take", r)
	}
}

// A Consume of the dead messages that waits is woken when a message dies:
// when its handler fails for the last time, and when it is taken for the
// last time.
func TestConsumeDeadWakes(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	hour := timed(func(t *timing) { t.poll = time.Hour })
	handled := make(chan string, 2)
	consume(t, q, func(ctx context.Context, m *Message) error {
		handled <- string(m.Body)
		return nil
	}, Dead(), hour)
	took := func(what, body string, start time.Time) {
		t.Helper()
		if b := recv(t, handled, what); b != body {
			t.Fatalf("%s: handled %q, want %q", what, b, body)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("%s: handled %v after, want at once", what, d)
		}
	}

	time.Sleep(50 * time.Millisecond) // the Consume of the dead messages waits
	start := time.Now()
	publish(t, q, "failed")
	live := consume(t, q, func(context.Context, *Message) error { return errors.New("failed") }, MaxAttempts(1), hour)
	took("a message whose handler failed for the last time", "failed", start)
	if err := live.stop(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}

	time.Sleep(50 * time.Millisecond)
	start = time.Now()
	insert(t, db, "jobs", stateTaken, 1, start.Add(-time.Millisecond), "taken") // with no signal
	consume(t, q, func(context.Context, *Message) error { return nil }, MaxAttempts(1), hour)
	took("a message taken for the last time", "taken", start)
}

// Consume with Dead and Sub handles the dead messages of a named
// subscription only.
func TestConsumeDeadSub(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "orders", Subscriptions("a", "b"))
	now := time.Now()
	insertDead(t, db, "orders", "a", now, "a", "")
	b := insertDead(t, db, "orders", "b", now, "b", "")
	got := make(chan Message, 2)
	consume(t, q, func(ctx context.Context, m *Message) error {
		got <- *m
		return nil
	}, Dead(), Sub("b"))
	if m := recv(t, got, "the dead message of b is handled"); m.ID != b {
		t.Fatalf("handled %+v, want message %d", m, b)
	}
	select {
	case m := <-got:
		t.Fatalf("handled %+v too", m)
	case <-time.After(100 * time.Millisecond):
	}
}

// A handler gets the error of the attempt before, none the first time, and
// a handler of dead messages gets why the message died, and when, each time.
// A message requeued starts again with no error.
func TestMessageError(t *testing.T) {
	type seen struct {
		err    string
		deadAt int64
	}
	// run handles the messages of q until n calls, failing those before
	// the last of each message with "failed <attempt>".
	run := func(t *testing.T, q *Queue, n int, opts ...ConsumeOption) []seen {
		t.Helper()
		calls := make(chan seen, n)
		r := consume(t, q, func(ctx context.Context, m *Message) error {
			s := seen{err: m.Error}
			if !m.DeadAt.IsZero() {
				s.deadAt = m.DeadAt.UnixMilli()
			}
			calls <- s
			if m.Attempt < n {
				return fmt.Errorf("failed %d", m.Attempt)
			}
			return nil
		}, append(opts, timed(func(t *timing) { t.backoff = func(int) time.Duration { return 10 * time.Millisecond } }))...)
		var out []seen
		for range n {
			out = append(out, recv(t, calls, "a call"))
		}
		if err := r.stop(t, 5*time.Second); err != nil {
			t.Fatal(err)
		}
		return out
	}
	check := func(t *testing.T, got []seen, want ...seen) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Fatalf("the handler saw %+v, want %+v", got, want)
		}
	}

	t.Run("live", func(t *testing.T) {
		db := openDB(t)
		q := newQueue(t, db, "jobs")
		publish(t, q, "x")
		check(t, run(t, q, 3), seen{}, seen{err: "failed 1"}, seen{err: "failed 2"})
	})
	t.Run("dead", func(t *testing.T) {
		db := openDB(t)
		q := newQueue(t, db, "jobs")
		deadAt := time.Now().Add(-time.Hour)
		insertDead(t, db, "jobs", "", deadAt, "x", "")
		at := ms(deadAt)
		check(t, run(t, q, 2, Dead()), seen{"failed", at}, seen{"failed", at})
	})
	t.Run("requeued", func(t *testing.T) {
		db := openDB(t)
		q := newQueue(t, db, "jobs")
		id := insertDead(t, db, "jobs", "", time.Now(), "x", "")
		if n, err := q.Requeue(t.Context(), id); err != nil || n != 1 {
			t.Fatalf("changed %d, want 1: %v", n, err)
		}
		check(t, run(t, q, 1), seen{})
	})
}

// A message a take made dead is told to OnError, also when a Consume of
// the dead messages handles it and deletes it at once, before the take
// read what it did.
func TestDeathToldWhenDeletedAtOnce(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	id := insert(t, db, "jobs", stateTaken, 3, time.Now().Add(-time.Millisecond), "last")
	fetched, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	pause := consumeFunc(func(c *consumeConfig) {
		c.trace = func(step string, _ time.Time, _ time.Duration) {
			if step == "fetch" {
				once.Do(func() {
					close(fetched)
					<-release
				})
			}
		}
	})
	rs := &reports{}
	consume(t, q, func(context.Context, *Message) error { return nil }, MaxAttempts(3), rs.option(), pause)
	recv(t, fetched, "the take read what it holds")
	consume(t, q, func(context.Context, *Message) error { return nil }, Dead())
	eventually(t, 5*time.Second, "the dead message is handled and deleted", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE id = ?`, id) == 0
	})
	close(release)
	eventually(t, 5*time.Second, "OnError hears the message died", func() bool {
		return slices.Contains(rs.lines(), fmt.Sprintf(`dead queue=jobs sub= id=%d attempt=3 error=%q`, id, leaseEnded))
	})
}
