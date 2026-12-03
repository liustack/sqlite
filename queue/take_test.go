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
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The messages a take made dead go to OnError once the connection that read
// them went back to the pool: OnError may write to the database, also with
// a pool of one connection.
func TestOnErrorWritesToDatabase(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	if _, err := db.Exec(`CREATE TABLE logged (msg TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	insert(t, db, "jobs", stateTaken, 1, time.Now().Add(-time.Millisecond), "last")
	db.SetMaxOpenConns(1)
	logged := make(chan error, 4)
	r := consume(t, q, func(context.Context, *Message) error { return nil }, MaxAttempts(1),
		OnError(func(e error) {
			_, err := db.ExecContext(context.Background(), `INSERT INTO logged VALUES (?)`, e.Error())
			logged <- err
		}))
	if err := recv(t, logged, "the error is written to the database"); err != nil {
		t.Fatal(err)
	}
	if err := r.stop(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}
}

// A panic in OnError is not recovered: it ends Consume, as it ends the
// program unless recovered, and leaves no connection of the pool taken.
// Consume's other goroutines stay.
func TestOnErrorPanics(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	insert(t, db, "jobs", stateTaken, 1, time.Now().Add(-time.Millisecond), "last")
	panicked := make(chan any, 1)
	go func() {
		defer func() { panicked <- recover() }()
		q.Consume(context.Background(), func(context.Context, *Message) error { return nil }, MaxAttempts(1),
			OnError(func(error) { panic("on error") }))
	}()
	if v := recv(t, panicked, "OnError panics"); v != "on error" {
		t.Fatalf("recovered %v, want the panic of OnError", v)
	}
	eventually(t, 2*time.Second, "no connection is taken", func() bool { return db.Stats().InUse == 0 })
}

// takingBlocks has the take of a message that waits call block() of db,
// holding the write lock as it runs.
func takingBlocks(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`CREATE TRIGGER taking AFTER UPDATE ON ` + defaultTable + `
		WHEN OLD.state = 0 AND NEW.state = 1 BEGIN SELECT block(); END`); err != nil {
		t.Fatal(err)
	}
}

// noRound keeps the Consumes of q from starting a round of cleanup within
// every, as one that started just now does.
func noRound(t *testing.T, q *Queue) {
	t.Helper()
	done, ok := q.cl.claim(q.lim.every, true)
	if !ok {
		t.Fatal("a round of cleanup runs")
	}
	q.cl.end(done)
}

// stateOf gives the state and the attempt of the message id.
func stateOf(t *testing.T, db *sql.DB, id int64) (state, attempt int) {
	t.Helper()
	if err := db.QueryRow(`SELECT state, attempt FROM `+defaultTable+` WHERE id = ?`, id).Scan(&state, &attempt); err != nil {
		t.Fatal(err)
	}
	return state, attempt
}

// A take that ran as ctx ended gives its messages back on its own
// connection: with a pool of one connection, which another caller gets as
// soon as the take gives it back and keeps past the busy timeout, they
// still go back, the take not counted.
func TestStopGivesBackOnTakeConn(t *testing.T) {
	db, b := blockingDB(t, "_pragma=busy_timeout(200)")
	q := newQueue(t, db, "jobs")
	publish(t, q, "m")
	takingBlocks(t, db)
	noRound(t, q)
	db.SetMaxOpenConns(1)
	r := consume(t, q, func(context.Context, *Message) error {
		t.Error("a message was handled after Consume stopped")
		return nil
	}, MaxAttempts(1))
	recv(t, b.in, "the take runs")
	r.cancel()
	other := make(chan *sql.Conn, 1)
	go func() {
		c, err := db.Conn(context.Background())
		if err != nil {
			t.Error(err)
		}
		other <- c
	}()
	time.Sleep(50 * time.Millisecond) // the other caller waits for the connection
	close(b.release)
	c := recv(t, other, "the other caller gets the connection")
	time.Sleep(400 * time.Millisecond) // past the busy timeout
	c.Close()
	if err := r.wait(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if state, attempt := stateOf(t, db, 1); state != stateWaiting || attempt != 0 {
		t.Fatalf("the message is in state %d, attempt %d, want waiting (0), never taken", state, attempt)
	}
}

// When the messages of a take that ran as ctx ended cannot be given back,
// Consume returns the error of ctx, and they come again once their hold
// ends, the take counted. OnError gets the error, a *notGivenBack, unless
// Consume returned first.
func TestStopGiveBackFails(t *testing.T) {
	db, b := blockingDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "m")
	takingBlocks(t, db)
	if _, err := db.Exec(`CREATE TRIGGER noback BEFORE UPDATE ON ` + defaultTable + `
		WHEN OLD.state = 1 AND NEW.state = 0 BEGIN SELECT RAISE(ABORT, 'cannot give back'); END`); err != nil {
		t.Fatal(err)
	}
	rs := &reports{}
	r := consume(t, q, func(context.Context, *Message) error {
		t.Error("a message was handled after Consume stopped")
		return nil
	}, rs.option())
	recv(t, b.in, "the take runs")
	r.cancel()
	close(b.release)
	if err := r.wait(t, 5*time.Second); err != nil {
		t.Fatalf("Consume returned %v, want the error of its context", err)
	}
	// Consume may return before OnError hears of it: then it is dropped.
	errs := databaseErrors(t, rs)
	if ng := (*notGivenBack)(nil); len(errs) > 1 || len(errs) == 1 && (!errors.As(errs[0], &ng) || !strings.Contains(errs[0].Error(), "cannot give back")) {
		t.Fatalf("OnError got %v, want the error of the give back, or nothing", errs)
	}
	if state, attempt := stateOf(t, db, 1); state != stateTaken || attempt != 1 {
		t.Fatalf("the message is in state %d, attempt %d, want taken (1) once", state, attempt)
	}
}

// A database closed as a take runs: the take reads what it took on its own
// connection, which the pool does not close while the take has it, and the
// handler that starts is cancelled as Consume sees the database closed.
func TestCloseAsTakeRuns(t *testing.T) {
	db, b := blockingDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "m")
	takingBlocks(t, db)
	cancelled := make(chan error, 1)
	r := consume(t, q, func(ctx context.Context, m *Message) error {
		<-ctx.Done()
		cancelled <- context.Cause(ctx)
		return ctx.Err()
	})
	recv(t, b.in, "the take runs")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	close(b.release)
	if err := r.wait(t, 5*time.Second); err == nil || !strings.Contains(err.Error(), "database is closed") {
		t.Fatalf("Consume when the database is closed: %v", err)
	}
	if cause := recv(t, cancelled, "the handler is cancelled"); !errors.Is(cause, errClosed) {
		t.Fatalf("the handler was cancelled by %v", cause)
	}
}

// A take gives OnError the messages it made dead once the handlers of those
// it holds started: an OnError slower than the hold does not let the hold of the others
// end, and another Consume does not take them while they are handled.
func TestSlowOnErrorKeepsHold(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	short := timed(func(t *timing) {
		t.lease, t.renew, t.poll = 300*time.Millisecond, 50*time.Millisecond, 20*time.Millisecond
	})
	insert(t, db, "jobs", stateTaken, 3, time.Now().Add(-time.Millisecond), "last")
	publish(t, q, "m")
	release := make(chan struct{})
	defer close(release)
	var calls atomic.Int32
	h := func(ctx context.Context, m *Message) error {
		calls.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	}
	logging, logged := make(chan struct{}), make(chan struct{})
	var first sync.Once
	consume(t, q, h, MaxAttempts(3), Workers(2), short, OnError(func(error) {
		first.Do(func() {
			close(logging)
			time.Sleep(600 * time.Millisecond) // twice the hold
			close(logged)
		})
	}))
	recv(t, logging, "OnError gets the message taken for the last time")
	consume(t, q, h, short)
	recv(t, logged, "OnError returns")
	time.Sleep(300 * time.Millisecond)
	if n := calls.Load(); n != 1 {
		t.Fatalf("the message went to %d handlers, want 1", n)
	}
}

// A handler does not start when the hold of its message would end before a
// renewal could extend it, as when the take took most of the hold: its
// message goes back, the take not counted, and is taken again.
func TestNoStartOnHoldEnding(t *testing.T) {
	db, b := blockingDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "m")
	takingBlocks(t, db)
	type call struct {
		attempt int
		cause   error
	}
	calls := make(chan call, 4)
	consume(t, q, func(ctx context.Context, m *Message) error {
		select {
		case <-ctx.Done():
			calls <- call{m.Attempt, context.Cause(ctx)}
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
			calls <- call{m.Attempt, nil}
			return nil
		}
	}, timed(func(t *timing) { t.lease, t.renew = 300*time.Millisecond, 50*time.Millisecond }))
	recv(t, b.in, "the take runs")
	time.Sleep(300 * time.Millisecond) // the hold ends as the take runs
	close(b.release)
	if c := recv(t, calls, "the message is handled"); c.attempt != 1 || c.cause != nil {
		t.Fatalf("the handler ran at attempt %d, its context ended by %v, want attempt 1 run to its end", c.attempt, c.cause)
	}
	eventually(t, 5*time.Second, "the message is done", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable) == 0
	})
}

// OnError may cancel the context of Consume, which then stops as when its
// context ends: on the failure of a handler, which OnError hears in the
// goroutine of the worker, and on a failure of the database, which it hears
// in a goroutine of its own.
func TestOnErrorCancels(t *testing.T) {
	for _, what := range []string{"handler", "database"} {
		t.Run(what, func(t *testing.T) {
			db := openDB(t)
			q := newQueue(t, db, "jobs")
			publish(t, q, "x")
			if what == "database" {
				failWrites(t, db)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			heard := make(chan error, 8)
			done := make(chan error, 1)
			go func() {
				done <- q.Consume(ctx, func(context.Context, *Message) error { return errors.New("fails") },
					OnError(func(err error) {
						heard <- err
						cancel()
					}))
			}()
			err := recv(t, heard, "OnError hears of the failure")
			if what == "database" && !errors.As(err, new(*DatabaseError)) || what == "handler" && !errors.As(err, new(*MessageError)) {
				t.Fatalf("OnError got %v", err)
			}
			if err := recv(t, done, "Consume returns"); err != context.Canceled {
				t.Fatalf("Consume returned %v, want the error of its context", err)
			}
		})
	}
}
