// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"fmt"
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
// holds never wait for f. f may cancel the context of Consume, which then
// stops as when the context ends, but f must not wait for Consume to
// return: Consume returns once each call of f it began has returned, and
// calls f no more after. A panic in f is not recovered: it ends the
// program, as a panic in any goroutine does.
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
	// NotWritten says that the result was not written, as the message was
	// no longer held for the handler: it went to the subscriptions the
	// queue got, was removed with its subscription (Unsubscribe) or
	// deleted (Delete), or its hold ended and it was taken again. The
	// message does not come again from this result.
	NotWritten bool
	// RetryAt is when the message comes again after a handler that
	// failed, the zero time when it does not.
	RetryAt time.Time
}

func (e *MessageError) Error() string {
	var what string
	switch {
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
}

func (e *DatabaseError) Error() string {
	if e.Recovered {
		return fmt.Sprintf("queue %q sub %q: the database works again after %v and %d failed tries, the last: %v",
			e.Queue, e.Sub, time.Since(e.Since).Round(time.Millisecond), e.Tries, e.Err)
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
	// Started is when the handler started.
	Started time.Time
	// Returned says the handler returned: its worker is free again.
	Returned bool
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
// OnError of a Consume, in a goroutine of its own, in order.
type notifier struct {
	f    func(error)
	mu   sync.Mutex
	list []error
	// ended is set once run is told to end: errors after are not given.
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

// add has run give err to f.
func (n *notifier) add(err error) {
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
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

// run gives the errors to f until end is called, and then those added
// before. It closes done as it returns.
func (n *notifier) run() {
	defer close(n.done)
	for {
		<-n.wake
		n.mu.Lock()
		list, ended := n.list, n.ended
		n.list = nil
		n.mu.Unlock()
		for _, err := range list {
			n.f(err)
		}
		if ended {
			return
		}
	}
}

// end has run give the errors added so far, and return. It waits for it.
func (n *notifier) end() {
	if n.f == nil {
		return
	}
	n.mu.Lock()
	n.ended = true
	n.mu.Unlock()
	select {
	case n.wake <- struct{}{}:
	default:
	}
	<-n.done
}
