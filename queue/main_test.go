// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// The test binary run with one of these set is another process that uses
// the queue of the database file named by the value.
const (
	pushEnv    = "QUEUE_TEST_PUSH"    // pushes one message and leaves
	consumeEnv = "QUEUE_TEST_CONSUME" // takes messages until it is killed
)

func TestMain(m *testing.M) {
	if path := os.Getenv(pushEnv); path != "" {
		os.Exit(asHelper(path, func(ctx context.Context, db *sql.DB, q *Queue) error {
			return q.Push(ctx, db, []byte("from another process"))
		}))
	}
	if path := os.Getenv(consumeEnv); path != "" {
		os.Exit(asHelper(path, consume))
	}
	os.Exit(m.Run())
}

// helper is the command that runs the test binary as another process.
func helper(env, path string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), env+"="+path)
	cmd.Stderr = os.Stderr
	return cmd
}

func asHelper(path string, f func(context.Context, *sql.DB, *Queue) error) int {
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=journal_mode(wal)")
	if err == nil {
		var q *Queue
		ctx := context.Background()
		if q, err = New(ctx, db, "jobs", Timeout(300*time.Millisecond), MaxAttempts(1000)); err == nil {
			err = f(ctx, db, q)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper:", err)
		return 1
	}
	return 0
}

// consume takes messages, notes each in the table seen and confirms it,
// four at a time, until the process is killed.
func consume(ctx context.Context, db *sql.DB, q *Queue) error {
	q.poll = 20 * time.Millisecond
	errs := make(chan error, 4)
	for range 4 {
		go func() {
			for {
				m, err := q.Pop(ctx)
				if err != nil {
					errs <- err
					return
				}
				if _, err := db.ExecContext(ctx, `INSERT INTO seen VALUES (?)`, string(m.Body)); err != nil {
					errs <- err
					return
				}
				time.Sleep(time.Duration(1+rand.IntN(4)) * time.Millisecond)
				if err := m.Ack(ctx); err != nil && err != ErrExpired {
					errs <- err
					return
				}
			}
		}()
	}
	return <-errs
}
