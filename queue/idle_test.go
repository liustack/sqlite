// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build unix

package queue

import (
	"context"
	"runtime"
	"testing"
	"time"
)

// cpuTime is processCPU, failing t when it fails.
func cpuTime(t *testing.T) time.Duration {
	t.Helper()
	d, err := processCPU()
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// A Consume with nothing to do uses next to no CPU: it looks for messages
// once a second, and the commits of its own process wake it. It handles a
// message before the second that is measured and one after, so it ran all
// along.
func TestIdleCPU(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	handled := make(chan string, 1)
	r := consume(t, q, func(_ context.Context, m *Message) error {
		handled <- string(m.Body)
		return nil
	})
	publish(t, q, "before")
	if b := recv(t, handled, "a message is handled before"); b != "before" {
		t.Fatalf("handled %q", b)
	}
	// Past its result, and the first round of cleanup.
	eventually(t, 5*time.Second, "the message is gone", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable) == 0
	})
	waitRounds()
	runtime.GC()
	used, start := cpuTime(t), time.Now()
	time.Sleep(time.Second)
	used, wall := cpuTime(t)-used, time.Since(start)
	r.alive(t)
	publish(t, q, "after")
	if b := recv(t, handled, "a message is handled after"); b != "after" {
		t.Fatalf("handled %q", b)
	}
	t.Logf("%v of CPU in %v", used, wall)
	if used > wall/50 {
		t.Fatalf("an idle Consume used %v of CPU in %v, want less than 2%%", used, wall)
	}
}
