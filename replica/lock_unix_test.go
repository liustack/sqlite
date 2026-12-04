// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build !windows

package replica

import (
	"os"

	"golang.org/x/sys/unix"
)

// lockForTest takes the lock of the open lock file f, as the replicator
// does.
func lockForTest(f *os.File) error { return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) }
