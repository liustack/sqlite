// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package capture

import (
	"testing"
	"time"
)

// Pending waits for no lock a writer of the database holds as it commits
// (sizeMu): sqlite.Stats calls it.
func TestPendingNoLock(t *testing.T) {
	var c Capturer
	c.addPending(1, 100, false)
	c.addPending(2, 50, true)
	c.sizeMu.Lock()
	defer c.sizeMu.Unlock()
	got := make(chan int64, 1)
	go func() { got <- c.Pending() }()
	select {
	case n := <-got:
		if n != 150 {
			t.Errorf("%d bytes pending, want 150", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Pending waits for the lock of the sizes")
	}
}
