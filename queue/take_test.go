// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"log/slog"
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
