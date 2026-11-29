// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A Pop whose statement to take a message did not run takes nothing back:
// the message another Queue took meanwhile stays with the one that has it.
func TestFailedTakeLeavesOthers(t *testing.T) {
	db := openDB(t)
	a := newQueue(t, db, "jobs")
	b := newQueue(t, db, "jobs")
	push(t, a, db, "x")
	// a has seen the message as it was pushed, and b takes it first.
	var id int64
	if err := db.QueryRow(`SELECT id FROM ` + DefaultTable).Scan(&id); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.ready = []candidate{{id: id}}
	a.mu.Unlock()
	m := pop(t, b)
	// a goes for it with a context that is done: its statement does not run.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, _, _, err := a.take(ctx, 0); got != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("take gave %+v, %v", got, err)
	}
	if r, _ := rowOf(t, db, DefaultTable, id); r.state != stateTaken || r.attempt != 1 {
		t.Fatalf("the message b holds: state %d, attempt %d, want taken on its first attempt", r.state, r.attempt)
	}
	if err := m.Ack(t.Context()); err != nil {
		t.Fatalf("Ack of the one that holds the message: %v", err)
	}
}

// A temporary table with the name of the queue's table, on the connection a
// message is pushed with, does not get the message: the queue is in the
// database file.
func TestTempTable(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	c, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, s := range []string{
		`CREATE TEMP TABLE ` + DefaultTable + ` (id INTEGER PRIMARY KEY AUTOINCREMENT, queue TEXT NOT NULL, body BLOB NOT NULL,
			state INTEGER NOT NULL, run_at INTEGER NOT NULL, attempt INTEGER NOT NULL DEFAULT 0, token INTEGER NOT NULL DEFAULT 0,
			dedup_key TEXT, error TEXT, created_at INTEGER NOT NULL, ended_at INTEGER)`,
		`CREATE UNIQUE INDEX temp.shadow_key ON ` + DefaultTable + `(queue, dedup_key) WHERE dedup_key IS NOT NULL`,
	} {
		if _, err := c.ExecContext(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	push(t, q, c, "x")
	if n := count(t, db, `SELECT count(*) FROM main.`+DefaultTable); n != 1 {
		t.Fatalf("%d messages in the database file, want 1", n)
	}
	if m := pop(t, q); string(m.Body) != "x" {
		t.Fatalf("got %q", m.Body)
	}
}

// A Pop whose context is done returns, also while another Pop of the Queue
// waits for a connection of a pool that has none free.
func TestPopLeavesWhileAnotherLooks(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	db.SetMaxOpenConns(1)
	only, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	long, stop := context.WithCancel(t.Context())
	first := make(chan error, 1)
	go func() {
		_, err := q.Pop(long) // waits for the connection
		first <- err
	}()
	for db.Stats().WaitCount == 0 {
		time.Sleep(time.Millisecond)
	}
	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	second := make(chan error, 1)
	go func() {
		_, err := q.Pop(short)
		second <- err
	}()
	select {
	case err := <-second:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("the second Pop: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("a Pop did not return 2 s after its context was done")
		defer func() { <-second }() // once the first is out of its way
	}
	stop()
	only.Close()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("the first Pop: %v", err)
	}
}

// The longest delay there is does not wrap around to the past, and the
// shortest time limit does not end before it began.
func TestTimesAtTheEdges(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs", Timeout(time.Nanosecond))
	push(t, q, db, "never", Delay(time.Duration(math.MaxInt64)))
	noPop(t, q, 50*time.Millisecond)
	if _, err := db.Exec(`DELETE FROM ` + DefaultTable); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		push(t, q, db, "x")
		before := time.Now()
		m := pop(t, q)
		if !m.Deadline.After(before) {
			t.Fatalf("taken after %v with a time limit that ended at %v", before, m.Deadline)
		}
		if err := m.Ack(t.Context()); err != nil && !errors.Is(err, ErrExpired) {
			t.Fatal(err)
		}
		if _, err := db.Exec(`DELETE FROM ` + DefaultTable); err != nil {
			t.Fatal(err)
		}
	}
}

// A Pop that took a message and came to read it only after its time limit,
// when another had taken and confirmed it, hands out nothing: not the row
// as the other left it, with the body gone.
func TestFetchAfterLosingHold(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	push(t, q, db, "x", Key("k"))
	c, _, _, err := q.candidate(t.Context(), 0)
	if err != nil || c == nil {
		t.Fatalf("candidate: %+v, %v", c, err)
	}
	token, deadline, err := q.claim(t.Context(), c)
	q.taken(c.id, token != 0)
	if err != nil || token == 0 {
		t.Fatalf("claim: token %d, %v", token, err)
	}
	// As another Queue does that takes the message again and confirms it.
	if _, err := db.Exec(`UPDATE `+DefaultTable+` SET state = 2, body = x'', token = token + 1 WHERE id = ?`, c.id); err != nil {
		t.Fatal(err)
	}
	if m, err := q.fetch(t.Context(), c, token, deadline); m != nil || err != nil {
		t.Fatalf("fetch gave %+v, %v: want nothing", m, err)
	}
}

// Group commit rolls a batch back when the context of one of its callers
// ends as its statement runs, and gives the other statements of the batch
// an error (SQLITE_ABORT_ROLLBACK). The statements of the queue are tried
// again then: Push, Pop and Ack do not fail because another caller left.
func TestOthersLeave(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	if _, err := db.Exec(`CREATE TABLE other (x)`); err != nil {
		t.Fatal(err)
	}
	const workers, each = 8, 40
	stop := make(chan struct{})
	var leavers, wg sync.WaitGroup
	var cut, handled atomic.Int64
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
	for range workers {
		wg.Go(func() {
			for range each {
				if err := q.Push(context.Background(), db, []byte("x")); err != nil {
					t.Errorf("Push: %v", err)
					return
				}
			}
			for range each {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				m, err := q.Pop(ctx)
				cancel()
				if err != nil {
					t.Errorf("Pop: %v", err)
					return
				}
				if err := m.Ack(context.Background()); err != nil {
					t.Errorf("Ack: %v", err)
					return
				}
				handled.Add(1)
			}
		})
	}
	wg.Wait()
	close(stop)
	leavers.Wait()
	if cut.Load() == 0 {
		t.Fatal("no write was cut short: the test tried nothing")
	}
	if n := handled.Load(); n != workers*each && !t.Failed() {
		t.Fatalf("%d messages handled, want %d", n, workers*each)
	}
	if n := count(t, db, `SELECT count(*) FROM `+DefaultTable); n != 0 && !t.Failed() {
		t.Fatalf("%d rows left", n)
	}
}
