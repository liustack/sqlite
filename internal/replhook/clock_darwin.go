// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replhook

import "golang.org/x/sys/unix"

// sysClock is CLOCK_MONOTONIC in nanoseconds, which on darwin is
// mach_continuous_time: it goes on while the machine sleeps, where Go's
// monotonic clock (mach_absolute_time) stops.
func sysClock() int64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		panic("replhook: CLOCK_MONOTONIC: " + err.Error())
	}
	return ts.Nano()
}
