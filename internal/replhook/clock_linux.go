// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replhook

import "golang.org/x/sys/unix"

// sysClock is CLOCK_BOOTTIME in nanoseconds: it goes on while the machine
// sleeps, where CLOCK_MONOTONIC, Go's monotonic clock, stops.
func sysClock() int64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		panic("replhook: CLOCK_BOOTTIME: " + err.Error())
	}
	return ts.Nano()
}
