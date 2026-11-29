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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// popN is the next batch, which must be there within a second.
func popN(t *testing.T, q *Queue, n int) []*Message {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	msgs, err := q.PopN(ctx, n)
	if err != nil {
		t.Fatalf("PopN: %v", err)
	}
	if len(msgs) == 0 {
		t.Fatal("PopN gave no message and no error")
	}
	return msgs
}

func bodies(msgs []*Message) string {
	var b []string
	for _, m := range msgs {
		b = append(b, string(m.Body))
	}
	return strings.Join(b, " ")
}

func ids(msgs []*Message) []int64 {
	var out []int64
	for _, m := range msgs {
		out = append(out, m.ID)
	}
	slices.Sort(out)
	return out
}

func pushMany(t *testing.T, q *Queue, db *sql.DB, n int) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range n {
		push(t, q, tx, strconv.Itoa(i))
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// PopN takes what is ready, the oldest first and no more than n, and does
// not wait for a full batch.
func TestPopN(t *testing.T) {
	db := openDB(t)
	ctx := t.Context()
	q := newQueue(t, db, "jobs")
	pushMany(t, q, db, 5)
	first := popN(t, q, 3)
	if got := bodies(first); got != "0 1 2" {
		t.Fatalf("the first batch: %q", got)
	}
	for _, m := range first {
		if m.Attempt != 1 || !m.Deadline.Equal(first[0].Deadline) || time.Until(m.Deadline) < 4*time.Minute {
			t.Fatalf("message %d: attempt %d, deadline %v", m.ID, m.Attempt, m.Deadline)
		}
		if r, _ := rowOf(t, db, DefaultTable, m.ID); r.state != stateTaken || r.attempt != 1 {
			t.Fatalf("the row of %d: %+v", m.ID, r)
		}
	}
	rest := popN(t, q, 10)
	if got := bodies(rest); got != "3 4" {
		t.Fatalf("the second batch: %q", got)
	}

	// Each message of a batch is a Message like any other.
	if err := first[0].Ack(ctx); err != nil {
		t.Fatal(err)
	}
	if err := first[1].Retry(ctx, hour, errors.New("later")); err != nil {
		t.Fatal(err)
	}
	if err := first[2].Fail(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := rest[0].Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := rest[1].Extend(ctx, hour); err != nil {
		t.Fatal(err)
	}

	// It waits for the first message and returns with it.
	got := make(chan []*Message, 1)
	go func() {
		msgs, _ := q.PopN(ctx, 10)
		got <- msgs
	}()
	if again := <-got; bodies(again) != "3" { // the one released
		t.Fatalf("after Release: %q", bodies(again))
	}
	go func() {
		msgs, _ := q.PopN(ctx, 10)
		got <- msgs
	}()
	select {
	case msgs := <-got:
		t.Fatalf("PopN of an empty queue gave %q", bodies(msgs))
	case <-time.After(50 * time.Millisecond):
	}
	push(t, q, db, "late")
	select {
	case msgs := <-got:
		if bodies(msgs) != "late" {
			t.Fatalf("after a push: %q", bodies(msgs))
		}
	case <-time.After(time.Second):
		t.Fatal("PopN slept through a push")
	}
}

func TestPopNBounds(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	push(t, q, db, "x")
	for _, n := range []int{0, -1, MaxBatch + 1} {
		if msgs, err := q.PopN(t.Context(), n); err == nil {
			t.Fatalf("PopN(%d) gave %d messages", n, len(msgs))
		}
	}
	if r, _ := rowOf(t, db, DefaultTable, 1); r.state != stateReady {
		t.Fatalf("the row: %+v", r)
	}
	if msgs := popN(t, q, 1); len(msgs) != 1 || msgs[0].Attempt != 1 {
		t.Fatalf("PopN(1): %d messages", len(msgs))
	}
}

// A message that has spent an attempt is handed out alone from then on, so
// that the message a process dies of takes the others of its batch with it
// once and no more.
func TestPopNAlone(t *testing.T) {
	db := openDB(t)
	ctx := t.Context()
	q := newQueue(t, db, "jobs", Timeout(50*time.Millisecond))
	pushMany(t, q, db, 4)
	batch := popN(t, q, 10)
	if len(batch) != 4 {
		t.Fatalf("the batch: %d", len(batch))
	}
	time.Sleep(60 * time.Millisecond) // the process died with its batch
	pushMany(t, q, db, 3)             // and these came since
	var alone []*Message
	for range 4 {
		msgs := popN(t, q, 10)
		if len(msgs) != 1 || msgs[0].Attempt != 2 {
			t.Fatalf("after the time limit: %d messages, the first on attempt %d", len(msgs), msgs[0].Attempt)
		}
		if err := msgs[0].Extend(ctx, hour); err != nil {
			t.Fatal(err)
		}
		alone = append(alone, msgs[0])
	}
	if !slices.Equal(ids(alone), ids(batch)) {
		t.Fatalf("alone came %v, the batch was %v", ids(alone), ids(batch))
	}
	fresh := popN(t, q, 10)
	if len(fresh) != 3 {
		t.Fatalf("the messages that never were taken: %d in a batch", len(fresh))
	}

	// Released, a message has its attempt back: one that never spent one is
	// in a batch again, one that did stays alone. So does one given back
	// with Retry.
	if err := fresh[0].Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := fresh[1].Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := alone[0].Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := fresh[2].Retry(ctx, 0, nil); err != nil {
		t.Fatal(err)
	}
	sizes := map[int]int{}
	for left := 4; left > 0; {
		msgs := popN(t, q, 10)
		sizes[len(msgs)]++
		left -= len(msgs)
		for _, m := range msgs {
			if err := m.Extend(ctx, hour); err != nil {
				t.Fatal(err)
			}
		}
	}
	if sizes[2] != 1 || sizes[1] != 2 {
		t.Fatalf("batches by size: %v, want one of 2 and two of 1", sizes)
	}
}

// AckAll confirms the messages still held and returns the others.
func TestAckAll(t *testing.T) {
	db := openDB(t)
	ctx := t.Context()
	q := newQueue(t, db, "jobs", Timeout(50*time.Millisecond))
	pushMany(t, q, db, 3)
	push(t, q, db, "k1", Key("a"))
	push(t, q, db, "k2", Key("b"))
	msgs := popN(t, q, 10)
	if len(msgs) != 5 {
		t.Fatalf("%d messages", len(msgs))
	}
	if expired, err := q.AckAll(ctx, nil); err != nil || expired != nil {
		t.Fatalf("AckAll of nothing: %v, %v", expired, err)
	}
	// Twice the same message is that message once.
	expired, err := q.AckAll(ctx, append(msgs[:5:5], msgs[0]))
	if err != nil || len(expired) != 0 {
		t.Fatalf("AckAll: %v expired, %v", ids(expired), err)
	}
	if n := count(t, db, `SELECT count(*) FROM `+DefaultTable+` WHERE state != ?`, stateDone); n != 0 {
		t.Fatalf("%d rows not confirmed", n)
	}
	if n := count(t, db, `SELECT count(*) FROM `+DefaultTable+` WHERE state = ? AND dedup_key IS NOT NULL AND length(body) = 0`, stateDone); n != 2 {
		t.Fatalf("%d messages with a key kept", n)
	}
	// A second time none is held.
	expired, err = q.AckAll(ctx, msgs)
	if err != nil || !slices.Equal(ids(expired), ids(msgs)) {
		t.Fatalf("the second AckAll: %v expired, %v", ids(expired), err)
	}

	// Some were taken again since: those come back, the others are confirmed.
	pushMany(t, q, db, 4)
	held := popN(t, q, 10)
	if len(held) != 4 {
		t.Fatalf("%d messages", len(held))
	}
	for _, m := range held[:2] {
		if err := m.Extend(ctx, hour); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(60 * time.Millisecond)
	var taken []*Message
	for range 2 {
		m := pop(t, q)
		if err := m.Extend(ctx, hour); err != nil {
			t.Fatal(err)
		}
		taken = append(taken, m)
	}
	expired, err = q.AckAll(ctx, held)
	if err != nil || !slices.Equal(ids(expired), ids(held[2:])) || !slices.Equal(ids(expired), ids(taken)) {
		t.Fatalf("AckAll: %v expired, %v, want %v", ids(expired), err, ids(held[2:]))
	}
	for _, m := range held[:2] {
		if _, ok := rowOf(t, db, DefaultTable, m.ID); ok {
			t.Fatalf("message %d was not confirmed", m.ID)
		}
	}
	for _, m := range taken {
		if r, ok := rowOf(t, db, DefaultTable, m.ID); !ok || r.state != stateTaken || r.token != m.token {
			t.Fatalf("message %d, held by another: %+v, %v", m.ID, r, ok)
		}
	}

	other := newQueue(t, db, "other")
	push(t, other, db, "x")
	if _, err := q.AckAll(ctx, []*Message{pop(t, other)}); err == nil {
		t.Fatal("AckAll took a message of another queue")
	}
}

// ReleaseAll gives back the messages still held, with their attempt, and
// ExtendAll moves their time limit.
func TestReleaseAllExtendAll(t *testing.T) {
	db := openDB(t)
	ctx := t.Context()
	q := newQueue(t, db, "jobs", Timeout(50*time.Millisecond))
	pushMany(t, q, db, 4)
	msgs := popN(t, q, 10)
	if len(msgs) != 4 {
		t.Fatalf("%d messages", len(msgs))
	}
	if _, err := q.ExtendAll(ctx, msgs, 0); err == nil {
		t.Fatal("ExtendAll by nothing gave no error")
	}
	expired, err := q.ExtendAll(ctx, msgs[:3], hour)
	if err != nil || len(expired) != 0 {
		t.Fatalf("ExtendAll: %v expired, %v", ids(expired), err)
	}
	for _, m := range msgs[:3] {
		if time.Until(m.Deadline) < 59*time.Minute {
			t.Fatalf("message %d: deadline %v", m.ID, m.Deadline)
		}
	}
	time.Sleep(60 * time.Millisecond)
	late := pop(t, q) // the one not extended
	if late.ID != msgs[3].ID || late.Attempt != 2 {
		t.Fatalf("taken again: %+v", late)
	}
	if err := late.Extend(ctx, hour); err != nil {
		t.Fatal(err)
	}
	was := msgs[3].Deadline
	expired, err = q.ExtendAll(ctx, msgs, 2*hour)
	if err != nil || len(expired) != 1 || expired[0] != msgs[3] {
		t.Fatalf("ExtendAll: %v expired, %v", ids(expired), err)
	}
	if !msgs[3].Deadline.Equal(was) || time.Until(msgs[0].Deadline) < hour {
		t.Fatalf("deadlines: %v, %v", msgs[3].Deadline, msgs[0].Deadline)
	}
	noPop(t, q, 30*time.Millisecond)

	expired, err = q.ReleaseAll(ctx, msgs)
	if err != nil || len(expired) != 1 || expired[0] != msgs[3] {
		t.Fatalf("ReleaseAll: %v expired, %v", ids(expired), err)
	}
	for _, m := range msgs[:3] {
		if r, _ := rowOf(t, db, DefaultTable, m.ID); r.state != stateReady || r.attempt != 0 {
			t.Fatalf("message %d released: %+v", m.ID, r)
		}
	}
	if r, _ := rowOf(t, db, DefaultTable, late.ID); r.state != stateTaken || r.attempt != 2 {
		t.Fatalf("the message held by another: %+v", r)
	}
	if again := popN(t, q, 10); len(again) != 3 {
		t.Fatalf("after ReleaseAll: a batch of %d", len(again))
	}
}

// Two Queues of one file, as two processes have them, and PopN beside Pop:
// no message is handed out twice, and none is left.
func TestPopNConcurrent(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	q2 := newQueue(t, db, "jobs")
	q.poll, q2.poll = 5*time.Millisecond, 5*time.Millisecond
	const pushers, each = 16, 200
	seen := make([]atomic.Int32, pushers*each)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var left atomic.Int64
	left.Store(pushers * each)
	var wg sync.WaitGroup
	for p := range pushers {
		wg.Go(func() {
			for i := range each {
				if err := q.Push(ctx, db, []byte(strconv.Itoa(p*each+i))); err != nil {
					if ctx.Err() == nil {
						t.Errorf("Push: %v", err)
					}
					cancel()
					return
				}
			}
		})
	}
	done := func(msgs []*Message) {
		for _, m := range msgs {
			n, _ := strconv.Atoi(string(m.Body))
			seen[n].Add(1)
		}
		if left.Add(-int64(len(msgs))) == 0 {
			cancel()
		}
	}
	for i := range 12 {
		from := []*Queue{q, q2}[i%2]
		wg.Go(func() {
			for {
				if i%4 == 3 {
					m, err := from.Pop(ctx)
					if err != nil {
						if ctx.Err() == nil {
							t.Errorf("Pop: %v", err)
						}
						return
					}
					if err := m.Ack(context.Background()); err != nil {
						t.Errorf("Ack: %v", err)
					}
					done([]*Message{m})
					continue
				}
				msgs, err := from.PopN(ctx, 7)
				if err != nil {
					if ctx.Err() == nil {
						t.Errorf("PopN: %v", err)
					}
					return
				}
				if expired, err := from.AckAll(context.Background(), msgs); err != nil || len(expired) != 0 {
					t.Errorf("AckAll: %v expired, %v", ids(expired), err)
				}
				done(msgs)
			}
		})
	}
	wg.Wait()
	for i := range seen {
		if n := seen[i].Load(); n != 1 {
			t.Fatalf("message %d was handed out %d times", i, n)
		}
	}
	if n := count(t, db, `SELECT count(*) FROM `+DefaultTable); n != 0 {
		t.Fatalf("%d rows left", n)
	}
}

// A PopN whose context ends as it takes its batch gives the batch back.
func TestPopNCancel(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	pushMany(t, q, db, 5)
	for i := range 200 {
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			time.Sleep(time.Duration(i) * 5 * time.Microsecond)
			cancel()
		}()
		msgs, err := q.PopN(ctx, 10)
		cancel()
		if err == nil {
			if expired, err := q.ReleaseAll(t.Context(), msgs); err != nil || len(expired) != 0 {
				t.Fatalf("ReleaseAll: %v, %v", ids(expired), err)
			}
		}
		if n := count(t, db, `SELECT count(*) FROM `+DefaultTable+` WHERE state = ? AND attempt = 0`, stateReady); n != 5 {
			t.Fatalf("round %d, PopN gave %v: %d messages ready and never taken, want 5", i, err, n)
		}
	}
}

// No statement of a batch reads the whole table: with a backlog, it would
// hold the write lock for as long.
func TestBatchPlans(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	for name, s := range map[string]string{
		"claimN": q.claimN, "fetchN": q.fetchN, "releaseN": q.releaseN,
		"ackDeleteAll": q.ackDeleteAll, "ackDeleteSome": q.ackDeleteSome,
		"ackKeepAll": q.ackKeepAll, "ackKeepSome": q.ackKeepSome,
		"releaseAll": q.releaseAll, "releaseSome": q.releaseSome,
		"extendAll": q.extendAll, "extendSome": q.extendSome,
	} {
		args := make([]any, 5)
		for i := range args {
			args[i] = `[[1,2]]`
		}
		for n := len(args); n > 0 && !strings.Contains(s, "?"+strconv.Itoa(n)); n-- {
			args = args[:n-1]
		}
		rows, err := db.Query(`EXPLAIN QUERY PLAN `+s, args...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			if f := strings.Fields(detail); len(f) >= 2 && f[0] == "SCAN" && (f[1] == DefaultTable || f[1] == "main."+DefaultTable || f[1] == "m") {
				t.Errorf("%s reads the whole table: %s\n%s", name, detail, s)
			}
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A queue of the same name in another database is another queue: its
// messages are refused, not told to be no longer held.
func TestBatchOtherFile(t *testing.T) {
	q := newQueue(t, openDB(t), "jobs")
	other := newQueue(t, openDB(t), "jobs")
	push(t, other, other.db, "x")
	m := pop(t, other)
	for name, f := range map[string]func() ([]*Message, error){
		"AckAll":     func() ([]*Message, error) { return q.AckAll(t.Context(), []*Message{m}) },
		"ReleaseAll": func() ([]*Message, error) { return q.ReleaseAll(t.Context(), []*Message{m}) },
		"ExtendAll":  func() ([]*Message, error) { return q.ExtendAll(t.Context(), []*Message{m}, hour) },
	} {
		if expired, err := f(); err == nil {
			t.Errorf("%s took a message of another file: %d expired", name, len(expired))
		}
	}
	if err := m.Ack(t.Context()); err != nil {
		t.Fatal(err)
	}
}
