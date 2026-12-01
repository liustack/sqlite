// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package vfs

import (
	"sync/atomic"
	"time"
)

// timing is the function SetTiming set, nil when none is.
var timing atomic.Pointer[func(path string, op Op, start time.Time, d time.Duration)]

// SetTiming has the VFS tell f how long each write, truncate and sync of a
// file with a name took, once it is done: start is when it began, d how
// long it took. For the measurement of the phases of a checkpoint
// (TestCleanupKeepsUp). nil turns it off.
func SetTiming(f func(path string, op Op, start time.Time, d time.Duration)) {
	if f == nil {
		timing.Store(nil)
		return
	}
	timing.Store(&f)
}

// timed tells SetTiming's function that op on the file named path began at
// start and is done.
func timed(path string, op Op, start time.Time) {
	if path == "" {
		return
	}
	if p := timing.Load(); p != nil {
		(*p)(path, op, start, time.Since(start))
	}
}
