// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// Package queuehook gives the queue (package queue) what it needs of the
// driver and the driver does not offer its users. Package sqlite fills it in
// as it is initialized.
package queuehook

import (
	"sync"
	"sync/atomic"
)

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
// than there is something new, never less. A write by another process does
// not fire it, nor one that reached the file as a database attached to
// another.
//
// A file has one Signal for as long as the process runs, whatever
// connections to it open and close.
type Signal struct {
	n       atomic.Uint64
	waiting atomic.Bool
	mu      sync.Mutex
	ch      chan struct{}
}

// Wait gives the count of the signal and a channel that is closed when it
// next fires. Whoever reads the file after Wait and finds nothing can sleep
// on the channel: a write that ended after Wait closes it.
func (s *Signal) Wait() (n uint64, fired <-chan struct{}) {
	s.mu.Lock()
	if s.ch == nil {
		s.ch = make(chan struct{})
	}
	ch := s.ch
	s.waiting.Store(true)
	n = s.n.Load()
	s.mu.Unlock()
	return n, ch
}

// Fire wakes those that wait. It does not block.
func (s *Signal) Fire() {
	s.n.Add(1)
	if !s.waiting.Load() {
		return
	}
	s.mu.Lock()
	if s.ch != nil {
		close(s.ch)
		s.ch = nil
	}
	s.waiting.Store(false)
	s.mu.Unlock()
}

// Of gives the Signal of the main database file of a connection of the
// driver, as sql.Conn.Raw hands it over. It fails for anything else, and
// for a database that has no file.
var Of func(driverConn any) (*Signal, error)
