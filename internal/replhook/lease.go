// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replhook

import (
	"errors"
	"fmt"
	"sync/atomic"
	"time"
)

// Clock is the clock the lease of a replica is measured on, in
// nanoseconds: a clock of the machine that goes on while the machine
// sleeps, so that a holder that slept knows it slept. It is never compared
// with another machine's.
func Clock() int64 { return sysClock() + clockSkew.Load() }

// clockSkew is what tests add to Clock (SetClockSkew).
var clockSkew atomic.Int64

// SetClockSkew moves Clock on by d from now on, for tests: a lease of 30
// seconds ends without waiting for them.
func SetClockSkew(d time.Duration) { clockSkew.Store(int64(d)) }

// ClockSkew is what SetClockSkew set.
func ClockSkew() time.Duration { return time.Duration(clockSkew.Load()) }

// ErrLeaseLost is under the error of a write to a database whose process
// does not hold the lease of its replica now (replica.Lease).
var ErrLeaseLost = errors.New("replica: this process does not hold the lease of the replica")

// A LeaseLostError is the error of a write refused because this process
// does not hold the lease of the replica of the database now.
// errors.Is(err, ErrLeaseLost) holds.
type LeaseLostError struct {
	Path  string        // the database
	Since time.Duration // since the last renewal that went through, 0 when none did
	Taken bool          // another machine took the lease: writes stay refused
}

func (e *LeaseLostError) Error() string {
	switch {
	case e.Taken:
		return fmt.Sprintf("%v: writes to %s are refused for good: another machine took the lease of its replica (start the program again to wait for it)", ErrLeaseLost, e.Path)
	case e.Since > 0:
		return fmt.Sprintf("%v: writes to %s are refused: the lease of its replica was last renewed %s ago, and goes to another machine 30s after that", ErrLeaseLost, e.Path, e.Since.Round(time.Second))
	}
	return fmt.Sprintf("%v: writes to %s are refused: this process does not hold the lease of its replica now", ErrLeaseLost, e.Path)
}

func (e *LeaseLostError) Unwrap() error { return ErrLeaseLost }

// A Gate says until when the process that holds the lease of the replica
// of a database may write it: the replicator sets it, and the driver reads
// it as a write takes the write lock and as a transaction commits. It lives
// in the memory of the process.
type Gate struct {
	db       string
	deadline atomic.Int64 // Clock until which writes go, 0 for none
	renewed  atomic.Int64 // Clock as the last renewal that went through was sent, 0 for none
	taken    atomic.Bool  // another machine took the lease
	// Handle is the driver's for the gate (its commit hook): set once, by
	// the driver.
	Handle uintptr
}

// NewGate is a gate of the database db that lets no write go yet.
func NewGate(db string) *Gate { return &Gate{db: db} }

// Set says writes go until the Clock deadline (0 for none), renewed is the
// Clock of the last renewal sent that went through, and taken says another
// machine took the lease. The deadline is written last, and never goes
// through 0 on the way: a write beside a renewal sees one deadline or the
// other.
func (g *Gate) Set(deadline, renewed int64, taken bool) {
	if taken {
		deadline = 0
	}
	g.renewed.Store(renewed)
	g.taken.Store(taken)
	g.deadline.Store(deadline)
}

// Read is what Set wrote.
func (g *Gate) Read() (deadline, renewed int64, taken bool) {
	return g.deadline.Load(), g.renewed.Load(), g.taken.Load()
}

// Refused is the error of a write to the database now: nil before the
// deadline, else a *LeaseLostError. It reads one word and the clock.
func (g *Gate) Refused() error {
	d := g.deadline.Load()
	now := Clock()
	if d != 0 && now < d {
		return nil
	}
	e := &LeaseLostError{Path: g.db, Taken: g.taken.Load()}
	if r := g.renewed.Load(); r > 0 && !e.Taken {
		e.Since = time.Duration(now - r)
	}
	return e
}

// SetLease gives the driver the gate of the database path, open in this
// process, whose replicator holds a lease of its replica, nil to take it
// away: from then on a write of this process to the file is refused, at
// the write lock and at its commit, once the gate says so.
var SetLease func(path string, g *Gate) error
