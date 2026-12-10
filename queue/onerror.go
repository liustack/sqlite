// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"fmt"
	"slices"
	"sync"
	"time"
)

// OnError has Consume give f each error it meets and does not return, as
// it goes on. Each is one of these, which errors.As tells apart:
//
//   - *MessageError: a handler failed or panicked, a message died, a
//     message taken and not run could not be given back, or the result of
//     a handler was not written.
//   - *DatabaseError: a statement of the database failed, Consume tries
//     again. Of each kind of statement (Op), f gets at most one each 5
//     seconds, counted from when it got the last, and the next one it
//     gets says how many failed in between and it did not get.
//   - *StuckError: a handler ran past MaxRun and has not returned 30
//     seconds after its context was cancelled, and later returned.
//   - On the queue of a table of package cdc, an error under
//     cdc.ErrChangesLost: dead messages of the subscription expired. An
//     error of the check of the table comes as a *DatabaseError of Op
//     "cleanup".
//
// Without OnError, Consume gives them to no one and writes no log:
// sqlite.Stats still shows the last error of the database, how many came,
// and the workers that are stuck. To log each, give OnError(func(err
// error) { slog.Error("queue", "err", err) }).
//
// f is called with no lock of Consume held, and may run in several
// goroutines at once. A *MessageError comes in the goroutine of the worker
// once the result of its message is written, and before the worker takes
// its next message, or in the goroutine of Consume once the handlers of
// the take that made the message dead started: a slow f slows the
// handling of messages, but never lets the hold of a message end. A
// *DatabaseError and a *StuckError come in a goroutine of their own, one
// at a time and in the order Consume met them, so that the renewals of the
// holds never wait for f. While f does not return, those that wait are
// kept few, at most one of each kind of statement and 2 for each worker:
// an error of a kind that still waits is not given to f, and counts in the
// Skipped of the next of that kind, and a handler stuck that returned
// before f heard of it is not told.
//
// f may cancel the context of Consume, which then stops as when the
// context ends, but f must not wait for Consume to return. As it returns,
// Consume waits for the call of f that runs, and makes no new call of the
// goroutine of its own: a *DatabaseError or a *StuckError that still
// waits is dropped. An f that never returns keeps Consume from returning.
// A panic in f is not recovered: it ends the program, as a panic in any
// goroutine does.
func OnError(f func(error)) ConsumeOption {
	return consumeFunc(func(c *consumeConfig) { c.onError = f })
}

// MessageError is an error of a message that Consume handed out: what its
// handler returned, or why the message died without a handler.
type MessageError struct {
	// Queue and Sub are the queue and the subscription of the message, ""
	// for the default one.
	Queue, Sub string
	// ID is the ID of the message, and Attempt the number of its take.
	ID      int64
	Attempt int
	// Err is what the handler returned, a *PanicError when it panicked,
	// or, when the message died with no handler, why it died. It is nil
	// when the result was not written and the handler returned nil.
	Err error
	// Dead says that the message is dead now: it failed for the last
	// time, the handler returned NoRetry, or it was taken MaxAttempts
	// times and not handled. With ConsumeDead, it says that the dead message is
	// given up.
	Dead bool
	// NotWritten says that the result was not written, and Dead and
	// RetryAt are not set: the message was no longer held for the handler,
	// as it went to the subscriptions the queue got, was removed with its
	// subscription (Unsubscribe) or deleted (Delete), or its hold ended and
	// it was taken again, or Consume returned or the database was closed
	// while the database failed to take the result. The message does not
	// come again from this result: in the last case it comes again once its
	// hold ends, the take counted.
	NotWritten bool
	// NotGivenBack says that the message was taken, and no handler ran it:
	// taken ahead with Prefetch, or taken as Consume stopped. The write that
	// gives it back, the take not counted, failed with Err. If it is still
	// held, it comes again once its hold ends, the take counted: Consume
	// does not look whether it is, and Delete may have deleted it, or
	// Unsubscribe removed it, in the meantime. ID is 0 for the messages
	// of a take that Consume could not read: all of them, or, after those it
	// read, the rest, so that a last one with ID 0 says the list is not
	// complete.
	NotGivenBack bool
	// RetryAt is when the message comes again after a handler that
	// failed, the zero time when it does not.
	RetryAt time.Time
	// stopped says the result was not written as Consume returned or the
	// database was closed first.
	stopped bool
}

func (e *MessageError) Error() string {
	var what string
	switch {
	case e.NotGivenBack:
		what = "taken and not given back, and no handler ran it: if it is still held, it comes again once its hold ends, the take counted"
	case e.NotWritten && e.stopped:
		what = "result not written: Consume stopped before the database took it"
	case e.NotWritten:
		what = "result not written: the message is no longer held for this handler"
	case e.Dead:
		what = "message is dead"
	default:
		what = "handler failed, the message comes again at " + e.RetryAt.Format(time.RFC3339)
	}
	s := fmt.Sprintf("queue %q sub %q: message %d, attempt %d: %s", e.Queue, e.Sub, e.ID, e.Attempt, what)
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

func (e *MessageError) Unwrap() error { return e.Err }

// PanicError is the error of a handler that panicked, or that called
// runtime.Goexit, as t.Fatal does.
type PanicError struct {
	// Value is what the handler panicked with, nil after runtime.Goexit.
	Value any
	// Stack is the stack of the goroutine of the handler as it panicked.
	Stack []byte
	// Goexit says the handler called runtime.Goexit, and did not panic.
	Goexit bool
}

func (p *PanicError) Error() string {
	if p.Goexit {
		return fmt.Sprintf("queue: the handler called runtime.Goexit\n\n%s", p.Stack)
	}
	return fmt.Sprintf("panic: %v\n\n%s", p.Value, p.Stack)
}

// DatabaseError says that a statement of the database failed for a
// Consume. Consume tries again on its own, and goes on once it works.
type DatabaseError struct {
	// Queue and Sub are the queue and the subscription of the Consume.
	Queue, Sub string
	// Op is the kind of statement that failed: "read", a look for
	// messages or for the subscription, "take", "renew", a renewal of the
	// holds, "result", the write of the result of a handler, or "cleanup",
	// a round of cleanup.
	Op string
	// Err is the error of the database.
	Err error
	// Skipped is how many statements of the same Op failed after the
	// *DatabaseError of that Op that OnError got before this one, and
	// before this one, and were not given to OnError: it gets at most one
	// of each Op each 5 seconds, counted from when it got the last.
	Skipped int
	// kind is Op, for the notifier.
	kind stmtKind
}

func (e *DatabaseError) Error() string {
	s := fmt.Sprintf("queue %q sub %q: %s failed, Consume tries again: %v", e.Queue, e.Sub, e.Op, e.Err)
	if e.Skipped > 0 {
		s += fmt.Sprintf(" (%d more %s errors before it, not told)", e.Skipped, e.Op)
	}
	return s
}

func (e *DatabaseError) Unwrap() error { return e.Err }

// StuckError says that a handler ran past MaxRun and has not returned 30
// seconds after its context was cancelled, or that it returned since. While
// it does not return, it holds its worker, and its message is no longer
// held for it: another Consume may take the message once its hold ends.
// Once each worker is stuck, Consume takes no message until one returns.
type StuckError struct {
	// Queue and Sub are the queue and the subscription of the message.
	Queue, Sub string
	// ID is the ID of the message, and Attempt the number of its take.
	ID      int64
	Attempt int
	// Started is when the handler started, the same in both errors of a
	// run: it tells apart two runs of a message with the same Attempt, as
	// after Requeue.
	Started time.Time
	// Returned says the handler returned: its worker is free again.
	Returned bool
	// run is the take of the run of the handler, by message and token: two
	// runs of a message with the same Attempt, as after Requeue, have
	// takes of their own.
	run holdKey
}

func (e *StuckError) Error() string {
	if e.Returned {
		return fmt.Sprintf("queue %q sub %q: the handler of message %d, attempt %d, that was stuck returned after %v",
			e.Queue, e.Sub, e.ID, e.Attempt, time.Since(e.Started).Round(time.Millisecond))
	}
	return fmt.Sprintf("queue %q sub %q: the handler of message %d, attempt %d, ran past MaxRun and does not return: it holds its worker",
		e.Queue, e.Sub, e.ID, e.Attempt)
}

// errorEvery is how often a *DatabaseError of each kind of statement may
// go to OnError at most.
const errorEvery = 5 * time.Second

// notifier gives the errors of the database and of handlers stuck to the
// OnError of a Consume, in a goroutine of its own, in the order they came.
// While f does not return, it keeps the errors that wait few: at most one
// *DatabaseError of each kind waits, and a handler stuck that returned
// before f heard of it is dropped, so no more than one of each kind and 2
// for each worker wait, as no more than Workers handlers are stuck at once.
type notifier struct {
	f func(error)
	// every is how often a *DatabaseError of each kind may go to f at
	// most: errorEvery, shorter in tests.
	every time.Duration
	mu    sync.Mutex
	// now is the clock, time.Now but in tests. Read with mu held.
	now func() time.Time
	// list is the errors that wait, in the order they came, each a
	// *DatabaseError or a *StuckError.
	list []error
	// kinds is what each kind of statement told: when f was given its last
	// *DatabaseError, whether one waits in list, and how many were skipped
	// since the last one was added to list.
	kinds [numKinds]struct {
		last    time.Time
		waits   bool
		skipped int
	}
	// ended is set once end is called: no error is given after.
	ended bool
	wake  chan struct{}
	done  chan struct{}
}

// newNotifier gives the notifier of f, and starts its goroutine unless f is
// nil.
func newNotifier(f func(error), every time.Duration) *notifier {
	n := &notifier{f: f, every: every, now: time.Now, wake: make(chan struct{}, 1), done: make(chan struct{})}
	if f != nil {
		go n.run()
	}
	return n
}

// add has run give err, a *StuckError, to f.
func (n *notifier) add(err *StuckError) {
	if n.f == nil {
		return
	}
	n.mu.Lock()
	if n.ended {
		n.mu.Unlock()
		return
	}
	n.fold(err)
	n.mu.Unlock()
	n.poke()
}

// database has run give e to f, unless one of its kind still waits, or f
// was given one less than every ago: then it counts in the Skipped of the
// next of its kind that f gets.
func (n *notifier) database(e *DatabaseError) {
	if n.f == nil {
		return
	}
	n.mu.Lock()
	if n.ended {
		n.mu.Unlock()
		return
	}
	k := &n.kinds[e.kind]
	if k.waits || !k.last.IsZero() && n.now().Sub(k.last) < n.every {
		k.skipped++
		n.mu.Unlock()
		return
	}
	e.Skipped, k.skipped = k.skipped, 0
	k.waits = true
	n.list = append(n.list, e)
	n.mu.Unlock()
	n.poke()
}

// other has run give err, an error that is none of the others, to f.
func (n *notifier) other(err error) {
	if n.f == nil {
		return
	}
	n.mu.Lock()
	if n.ended {
		n.mu.Unlock()
		return
	}
	n.list = append(n.list, err)
	n.mu.Unlock()
	n.poke()
}

// poke wakes run.
func (n *notifier) poke() {
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

// fold adds e to the list, or drops it with the error that says the
// handler got stuck when that one still waits. n.mu is held.
func (n *notifier) fold(e *StuckError) {
	if e.Returned {
		k := slices.IndexFunc(n.list, func(w error) bool {
			s, ok := w.(*StuckError)
			return ok && !s.Returned && s.run == e.run
		})
		if k >= 0 {
			// f did not hear it was stuck: it hears of neither.
			n.list = slices.Delete(n.list, k, k+1)
			return
		}
	}
	n.list = append(n.list, e)
}

// run gives the errors to f, one at a time, until end is called. It closes
// done as it returns.
func (n *notifier) run() {
	defer close(n.done)
	for {
		<-n.wake
		for {
			n.mu.Lock()
			if n.ended || len(n.list) == 0 {
				ended := n.ended
				n.mu.Unlock()
				if ended {
					return
				}
				break
			}
			err := n.list[0]
			n.list = slices.Delete(n.list, 0, 1)
			if d, ok := err.(*DatabaseError); ok {
				// The next of its kind counts from now, as f gets it.
				k := &n.kinds[d.kind]
				k.last, k.waits = n.now(), false
			}
			n.mu.Unlock()
			n.f(err)
		}
	}
}

// end has run give no more errors, drops those that wait, and waits for the
// call of f that runs, if one does.
func (n *notifier) end() {
	if n.f == nil {
		return
	}
	n.mu.Lock()
	n.ended = true
	n.list = nil
	n.mu.Unlock()
	n.poke()
	<-n.done
}

// waiting is how many errors wait to be given to f.
func (n *notifier) waiting() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.list)
}
