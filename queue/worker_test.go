// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// work is the loop docs/queue.md shows for running handlers on a queue: the
// tests below check that Push, Pop and the four ways out of a message are
// enough to build it. It runs h on each message with n goroutines until ctx
// is done, and returns the first error of the queue itself.
//
// A handler that returns nil confirms the message. One that fails or panics
// has it tried again later. One cut short because ctx ended gives it back
// without spending the attempt. h gets a context that ends at the time limit
// of the message, and must return when it does.
func work(ctx context.Context, q *Queue, n int, h func(context.Context, *Message) error) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Go(func() {
			for {
				m, err := q.Pop(ctx)
				if err != nil {
					if ctx.Err() == nil {
						errs <- err // the database, not the shutdown
						stop()
					}
					return
				}
				hctx, cancel := context.WithDeadline(ctx, m.Deadline)
				herr := safely(hctx, h, m)
				cancel()
				// The answer is written also when ctx has ended.
				bg := context.WithoutCancel(ctx)
				switch {
				case herr == nil:
					err = m.Ack(bg)
				case ctx.Err() != nil:
					err = m.Release(bg)
				default:
					err = m.Retry(bg, backoff(m.Attempt), herr)
				}
				if err != nil && !errors.Is(err, ErrExpired) {
					errs <- err // the answer was not written: the message comes again
					stop()
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	return <-errs
}

// safely runs h and turns a panic into an error.
func safely(ctx context.Context, h func(context.Context, *Message) error, m *Message) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return h(ctx, m)
}

// backoff is the wait before the next attempt: 10 ms here, doubling.
func backoff(attempt int) time.Duration {
	return 10 * time.Millisecond << min(attempt-1, 10)
}

func TestWork(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs", Timeout(100*time.Millisecond), MaxAttempts(4))
	for _, body := range []string{"ok", "panics once", "too slow once", "always fails"} {
		push(t, q, db, body)
	}
	var mu sync.Mutex
	attempts := map[string][]int{}
	left := map[string][]time.Duration{}
	var done atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		finished <- work(ctx, q, 3, func(ctx context.Context, m *Message) error {
			body := string(m.Body)
			mu.Lock()
			attempts[body] = append(attempts[body], m.Attempt)
			left[body] = append(left[body], time.Until(m.Deadline))
			mu.Unlock()
			switch {
			case body == "panics once" && m.Attempt == 1:
				panic("boom")
			case body == "too slow once" && m.Attempt == 1:
				<-ctx.Done() // the time limit of the message
				return ctx.Err()
			case body == "always fails":
				return errors.New("no")
			}
			done.Add(1)
			return nil
		})
	}()
	deadline := time.Now().Add(10 * time.Second)
	for count(t, db, `SELECT count(*) FROM `+DefaultTable+` WHERE state IN (?, ?)`, stateReady, stateTaken) > 0 {
		if time.Now().After(deadline) {
			mu.Lock()
			t.Fatalf("messages still wait: handled so far %v", attempts)
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	for body, want := range map[string]int{"ok": 1, "panics once": 2, "too slow once": 2, "always fails": 4} {
		if got := attempts[body]; len(got) != want || got[len(got)-1] != want {
			t.Errorf("%q was handled with attempts %v, want %d of them (time left as each began: %v)", body, got, want, left[body])
		}
	}
	mu.Unlock()
	if n := done.Load(); n != 3 {
		t.Errorf("%d messages handled to the end, want 3", n)
	}
	var id int64
	var cause string
	if err := db.QueryRow(`SELECT id, error FROM `+DefaultTable+` WHERE state = ?`, stateDead).Scan(&id, &cause); err != nil || cause != "no" {
		t.Fatalf("the dead message: %v, error %q: want the one that always fails", err, cause)
	}
	if n := count(t, db, `SELECT count(*) FROM `+DefaultTable); n != 1 {
		t.Fatalf("%d rows left, want the dead one only", n)
	}

	cancel()
	if err := <-finished; err != nil {
		t.Fatalf("work: %v", err)
	}

	// Stopping: the handler is cut short, the message is given back and the
	// attempt does not count. The time limit of this queue is long: with
	// the 100 ms of the other, the limit can end the handler before the
	// test stops the work, and then the attempt counts.
	slow := newQueue(t, db, "slow", Timeout(time.Minute))
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	blocking := make(chan struct{})
	go func() {
		finished <- work(ctx, slow, 3, func(ctx context.Context, m *Message) error {
			close(blocking)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	push(t, slow, db, "blocks")
	select {
	case <-blocking: // the handler has the message
	case <-time.After(10 * time.Second):
		t.Fatal("the message was not handed to the handler")
	}
	cancel()
	if err := <-finished; err != nil {
		t.Fatalf("work: %v", err)
	}
	var state, attempt int
	if err := db.QueryRow(`SELECT state, attempt FROM `+DefaultTable+` WHERE id <> ?`, id).Scan(&state, &attempt); err != nil || state != stateReady || attempt != 0 {
		t.Fatalf("the message cut short by stopping: state %d, attempt %d, %v: want it waiting with no attempt spent", state, attempt, err)
	}
}
