// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package capture

import (
	"testing"
	"time"
)

// Pending, Lag and Stopped wait for no lock a writer of the database holds
// as it commits (sizeMu, mu): sqlite.Stats calls them.
func TestPendingNoLock(t *testing.T) {
	c := Capturer{mu: newLock()}
	staged := time.Now().Add(-time.Minute)
	c.addPending(1, 100, false, staged.UnixMilli())
	c.addPending(2, 50, true, time.Now().UnixMilli())
	c.sizeMu.Lock()
	defer c.sizeMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	type got struct {
		n       int64
		lag     time.Duration
		stopped error
	}
	ch := make(chan got, 1)
	go func() { ch <- got{c.Pending(), c.Lag(staged.Add(time.Minute)), c.Stopped()} }()
	select {
	case g := <-ch:
		if g.n != 150 || g.lag < time.Minute || g.lag > time.Minute+time.Millisecond || g.stopped != nil {
			t.Errorf("%d bytes pending, lag %v, stopped %v, want 150, 1m, nil", g.n, g.lag, g.stopped)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Pending, Lag or Stopped waits for a lock")
	}
}
