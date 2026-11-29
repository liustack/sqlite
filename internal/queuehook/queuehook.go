// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// Package queuehook gives the queue (package queue) what it needs of the
// driver and the driver does not offer its users. Package sqlite fills it in
// as it is initialized.
package queuehook

import "sync/atomic"

// Wake, given as the last argument of a statement, is not bound: it tells
// the driver that what the statement writes is something a queue waits
// for. The Signal of the file fires when the write the statement is part of
// ends: the statement itself in autocommit mode, also when group commit ran
// it on another connection, or its transaction.
type Wake struct{}

// Signal tells that a write that carried Wake ended in this process, on one
// database file: a hint to look at the file again. The driver fires it as
// the connection that ran the write gives the file's write lock back, after
// what it committed can be read. It also fires when that write failed or
// was rolled back, and the queue fires it itself, so it tells more often
// than there is something new. It tells less in these cases, which whoever
// waits covers by looking again now and then: a write by another process, a
// write that reached the file as a database attached to another, and a
// write on a connection that still had rows of another write to read
// (RETURNING), which is there only once those rows are closed.
//
// A file has one Signal for as long as the process runs, whatever
// connections to it open and close.
type Signal struct {
	n       atomic.Uint64
	waiting atomic.Bool
	ch      atomic.Pointer[chan struct{}]
}

// Wait gives the count of the signal and a channel that is closed when it
// next fires. Whoever reads the file after Wait and finds nothing can sleep
// on the channel: a write that ended after Wait closes it. The channel may
// be closed already, when a Fire ran beside the Wait: then the count is the
// one after that Fire.
func (s *Signal) Wait() (n uint64, fired <-chan struct{}) {
	ch := s.ch.Load()
	for ch == nil {
		c := make(chan struct{})
		s.ch.CompareAndSwap(nil, &c)
		ch = s.ch.Load()
	}
	// The channel is read before waiting is set, and the count after: a
	// Fire that does not see waiting set moved the count before this reads
	// it, and one that sees it closes this channel or a later one, which
	// it puts in place only after it cleared waiting.
	s.waiting.Store(true)
	return s.n.Load(), *ch
}

// Fire wakes those that wait. It takes no lock and does not block: the
// driver calls it with the write lock of the file in its hands.
func (s *Signal) Fire() {
	s.n.Add(1)
	if !s.waiting.Load() {
		return
	}
	s.waiting.Store(false)
	next := make(chan struct{})
	if old := s.ch.Swap(&next); old != nil {
		close(*old)
	}
}

// Of gives the Signal of the main database file of a connection of the
// driver, as sql.Conn.Raw hands it over. It fails for anything else, and
// for a database that has no file.
var Of func(driverConn any) (*Signal, error)
