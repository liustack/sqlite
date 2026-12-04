// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replhook

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var queryInterruptTime = windows.NewLazySystemDLL("kernel32.dll").NewProc("QueryInterruptTime")

// sysClock is the interrupt time (QueryInterruptTime) in nanoseconds: it
// goes on while the machine sleeps, where the unbiased interrupt time
// stops.
func sysClock() int64 {
	var t uint64 // in units of 100 ns
	queryInterruptTime.Call(uintptr(unsafe.Pointer(&t)))
	return int64(t) * 100
}
