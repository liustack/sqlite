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
//   - *MessageError: a handler failed or panicked, a message died, or the
//     result of a handler was not written as its message was no longer
//     held for it.
//   - *DatabaseError: the database began to fail for Consume, once, and
//     works again, once more.
//   - *StuckError: a handler ran past MaxRun and has not returned 30
//     seconds after its context was cancelled, and later returned.
//
// Without OnError, Consume gives them to no one and writes no log:
// sqlite.Stats still shows a database that fails and workers that are
// stuck. To log each, give OnError(func(err error) { slog.Error("queue",
// "err", err) }).
//
// f is called with no lock of Consume held, and may run in several
// goroutines at once. A *MessageError comes in the goroutine of the worker
// once the result of its message is written, and before the worker takes
// its next message, or in the goroutine of Consume once the handlers of
// the take that made the message dead started: a slow f slows the
// handling of messages, but never lets the hold of a message end. A
// *DatabaseError and a *StuckError come in a goroutine of their own, one
// at a time and in the order they happened, so that the renewals of the
// holds never wait for f. While f does not return, those that wait are
// kept few, at most 2 of the database and 2 for each worker: a failure
// that began and ended before f heard of it, and failed again, is one
// failure, and a handler stuck that returned before f heard of it is not
// told. Each that began is followed by its end, and the last says how
// things stand.
//
// f may cancel the context of Consume, which then stops as when the
// context ends, but f must not wait for Consume to return. As it returns,
// Consume waits for the calls of f that run, and makes no new call of the
// goroutine of its own: a *DatabaseError or a *StuckError that still
// waits is dropped. When it returns while the database fails, the
// failure has no end: the last *DatabaseError says that the database
// fails, and each result Consume gave up on has its *MessageError with
// NotWritten. An f that never returns keeps Consume from returning.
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
	// times and not handled. With Dead(), it says that the dead message is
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

// DatabaseError says that the database fails for a Consume, or works for
// it again. Consume tries again on its own, and goes on once it works.
type DatabaseError struct {
	// Queue and Sub are the queue and the subscription of the Consume.
	Queue, Sub string
	// Since is when the database began to fail, with no success since.
	Since time.Time
	// Tries is how many statements failed since then.
	Tries int
	// Err is the last error of the database.
	Err error
	// Recovered says the database works again: the failure that began at
	// Since is over.
	Recovered bool
	// at is when the failure was over, with Recovered.
	at time.Time
}

func (e *DatabaseError) Error() string {
	if e.Recovered {
		return fmt.Sprintf("queue %q sub %q: the database works again after %v and %d failed tries, the last: %v",
			e.Queue, e.Sub, e.at.Sub(e.Since).Round(time.Millisecond), e.Tries, e.Err)
	}
	return fmt.Sprintf("queue %q sub %q: the database fails, Consume tries again: %v", e.Queue, e.Sub, e.Err)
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

// notifier gives the errors of the database and of handlers stuck to the
// OnError of a Consume, in a goroutine of its own, in order. While f does
// not return, it keeps the errors that wait few: each fails and works again
// in turn, so a pair that waits whole is folded into the failure around it,
// and a handler stuck that returned before f heard of it is dropped. At
// most 2 errors of the database wait, and 2 for each worker, as no more
// than Workers handlers are stuck at once (fold).
type notifier struct {
	f  func(error)
	mu sync.Mutex
	// list is the errors that wait, in the order they came, each a
	// *DatabaseError or a *StuckError.
	list []error
	// began is the Since of the last *DatabaseError that began and was
	// given or waits, and folded the tries of the failures folded into it:
	// the one that says it is over carries them.
	began  time.Time
	folded int
	// ended is set once end is called: no error is given after.
	ended bool
	wake  chan struct{}
	done  chan struct{}
}

// newNotifier gives the notifier of f, and starts its goroutine unless f is
// nil.
func newNotifier(f func(error)) *notifier {
	n := &notifier{f: f, wake: make(chan struct{}, 1), done: make(chan struct{})}
	if f != nil {
		go n.run()
	}
	return n
}

// add has run give err, a *DatabaseError or a *StuckError, to f.
func (n *notifier) add(err error) {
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
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

// fold adds err to the list, or folds it into what waits. n.mu is held.
func (n *notifier) fold(err error) {
	switch e := err.(type) {
	case *DatabaseError:
		i := slices.IndexFunc(n.list, func(w error) bool { _, ok := w.(*DatabaseError); return ok })
		var first, second *DatabaseError
		if i >= 0 {
			first = n.list[i].(*DatabaseError)
			if j := slices.IndexFunc(n.list[i+1:], func(w error) bool { _, ok := w.(*DatabaseError); return ok }); j >= 0 {
				second = n.list[i+1+j].(*DatabaseError)
			}
		}
		switch {
		case !e.Recovered && second != nil && !first.Recovered:
			// Began, recovered and began again while f did not hear: one
			// failure, which began as the first did.
			n.folded += second.Tries
			n.list = slices.DeleteFunc(n.list, func(w error) bool { return w == error(second) })
		case !e.Recovered:
			n.began = e.Since
			n.list = append(n.list, e)
		case second != nil && first.Recovered:
			// Recovered, began and recovered again while f did not hear: the
			// failure f heard of goes on until now. Its end goes where the
			// last end came, after what came in between, as a handler stuck.
			r := *first
			r.Tries += e.Tries
			r.Err, r.at = e.Err, e.at
			n.began = r.Since
			n.list = slices.DeleteFunc(n.list, func(w error) bool { return w == error(first) || w == error(second) })
			n.list = append(n.list, &r)
		default:
			r := *e
			r.Since = n.began
			r.Tries += n.folded
			n.folded = 0
			n.list = append(n.list, &r)
		}
	case *StuckError:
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
	select {
	case n.wake <- struct{}{}:
	default:
	}
	<-n.done
}

// waiting is how many errors wait to be given to f.
func (n *notifier) waiting() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.list)
}
