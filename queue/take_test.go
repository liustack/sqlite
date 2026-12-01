// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// logFunc is a slog.Handler that calls itself with each record.
type logFunc func(context.Context, slog.Record) error

func (f logFunc) Enabled(context.Context, slog.Level) bool        { return true }
func (f logFunc) Handle(ctx context.Context, r slog.Record) error { return f(ctx, r) }
func (f logFunc) WithAttrs([]slog.Attr) slog.Handler              { return f }
func (f logFunc) WithGroup(string) slog.Handler                   { return f }

// The messages a take made dead are logged once the connection that read
// them went back to the pool: a Logger may write to the database, also
// with a pool of one connection.
func TestLoggerWritesToDatabase(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	if _, err := db.Exec(`CREATE TABLE logged (msg TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	insert(t, db, "jobs", stateTaken, 1, time.Now().Add(-time.Millisecond), "last")
	db.SetMaxOpenConns(1)
	logged := make(chan error, 4)
	r := consume(t, q, func(context.Context, *Message) error { return nil }, MaxAttempts(1),
		Logger(slog.New(logFunc(func(ctx context.Context, r slog.Record) error {
			_, err := db.ExecContext(ctx, `INSERT INTO logged VALUES (?)`, r.Message)
			logged <- err
			return err
		}))))
	if err := recv(t, logged, "the record is written to the database"); err != nil {
		t.Fatal(err)
	}
	if err := r.stop(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}
}

// A Logger that panics leaves no connection of the pool taken. The panic
// ends Consume, as it ends the program unless recovered, and Consume's
// other goroutines stay.
func TestLoggerPanics(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	insert(t, db, "jobs", stateTaken, 1, time.Now().Add(-time.Millisecond), "last")
	panicked := make(chan any, 1)
	go func() {
		defer func() { panicked <- recover() }()
		q.Consume(context.Background(), func(context.Context, *Message) error { return nil }, MaxAttempts(1),
			Logger(slog.New(logFunc(func(context.Context, slog.Record) error { panic("logger") }))))
	}()
	if v := recv(t, panicked, "the Logger panics"); v != "logger" {
		t.Fatalf("recovered %v, want the panic of the Logger", v)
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
// Consume returns the error: they come again once their hold ends, the
// take counted.
func TestStopGiveBackFails(t *testing.T) {
	db, b := blockingDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "m")
	takingBlocks(t, db)
	if _, err := db.Exec(`CREATE TRIGGER noback BEFORE UPDATE ON ` + defaultTable + `
		WHEN OLD.state = 1 AND NEW.state = 0 BEGIN SELECT RAISE(ABORT, 'cannot give back'); END`); err != nil {
		t.Fatal(err)
	}
	r := consume(t, q, func(context.Context, *Message) error {
		t.Error("a message was handled after Consume stopped")
		return nil
	})
	recv(t, b.in, "the take runs")
	r.cancel()
	close(b.release)
	if err := r.wait(t, 5*time.Second); err == nil || !strings.Contains(err.Error(), "cannot give back") {
		t.Fatalf("Consume returned %v, want the error of the give back", err)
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

// A take logs the messages it made dead once the handlers of those it holds
// started: a Logger slower than the hold does not let the hold of the others
// end, and another Consume does not take them while they are handled.
func TestSlowLoggerKeepsHold(t *testing.T) {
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
	consume(t, q, h, MaxAttempts(3), Workers(2), short, Logger(slog.New(logFunc(func(context.Context, slog.Record) error {
		first.Do(func() {
			close(logging)
			time.Sleep(600 * time.Millisecond) // twice the hold
			close(logged)
		})
		return nil
	}))))
	recv(t, logging, "the message taken for the last time is logged")
	consume(t, q, h, short)
	recv(t, logged, "the record is written")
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
