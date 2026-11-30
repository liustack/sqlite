// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build unix

package queue

import (
	"context"
	"syscall"
	"testing"
	"time"
)

// cpuTime is the CPU time the process used so far, in user and system
// mode.
func cpuTime(t *testing.T) time.Duration {
	t.Helper()
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		t.Fatal(err)
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

// A Consume with nothing to do uses next to no CPU: it looks for messages
// once a second, and the commits of its own process wake it.
func TestIdleCPU(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	consume(t, q, func(context.Context, *Message) error { return nil })
	// Past its start and its first round of cleanup.
	time.Sleep(300 * time.Millisecond)
	used, start := cpuTime(t), time.Now()
	time.Sleep(time.Second)
	used, wall := cpuTime(t)-used, time.Since(start)
	t.Logf("%v of CPU in %v", used, wall)
	if used > wall/50 {
		t.Fatalf("an idle Consume used %v of CPU in %v, want less than 2%%", used, wall)
	}
}
