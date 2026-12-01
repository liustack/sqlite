// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package csqlite

import (
	"testing"
	"time"
)

// busyRow calls host_busy as SQLite calls its busy handler while a lock
// stays taken, with try between two calls, until it gives up, and says how
// long that took and how many calls it made.
func busyRow(c *Conn, timeout int, try time.Duration) (took time.Duration, calls int) {
	start := time.Now()
	for host_busy(c.sp, uintptr(timeout), uintptr(calls)) != 0 {
		calls++
		time.Sleep(try)
	}
	return time.Since(start), calls + 1
}

// A wait that looks again each millisecond, as for another process, gives
// up once its busy timeout has passed on the clock. Each try between two
// sleeps counts: on windows a try for SQLite's SHARED lock sleeps 2 ms
// while another process commits, and with every core busy a goroutine back
// from a lock call can wait for one. Those uncounted, a busy timeout of 5 s
// lasted about three times as long.
func TestBusyPollsCountTheClock(t *testing.T) {
	c := open(t, ":memory:")
	c.SetBusy(func(sleep time.Duration, late bool, interrupted <-chan struct{}) (bool, bool) {
		time.Sleep(min(sleep, time.Millisecond))
		return true, true
	}, nil)
	took, calls := busyRow(c, 200, 2*time.Millisecond)
	t.Logf("gave up after %v and %d calls", took, calls)
	if took < 200*time.Millisecond || took > 260*time.Millisecond {
		t.Errorf("a busy timeout of 200 ms ran out after %v", took)
	}
}

// A wait for a connection of the process counts the sleeps it asked for, as
// SQLite's own handler does, not the time they took: a goroutine woken late
// on a busy machine does not give up after fewer tries than SQLite would.
func TestBusyWaitsCountTheSleeps(t *testing.T) {
	c := open(t, ":memory:")
	c.SetBusy(func(sleep time.Duration, late bool, interrupted <-chan struct{}) (bool, bool) {
		time.Sleep(2 * sleep)
		return true, false
	}, nil)
	// SQLite's handler sleeps 1, 2, 5, 10, 15, 20 and 25 ms, then the 22
	// left of 100 ms, and gives up at the next call.
	took, calls := busyRow(c, 100, 0)
	t.Logf("gave up after %v and %d calls", took, calls)
	if calls != 9 {
		t.Errorf("gave up at call %d, after %v, want 9 as SQLite", calls, took)
	}
}
