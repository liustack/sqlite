// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replhook

import (
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// queryInterruptTime is QueryInterruptTime, which kernelbase.dll exports
// (kernel32.dll does not, whatever its documentation says), and the API
// set of the real-time functions too.
var queryInterruptTime = sync.OnceValue(func() *windows.LazyProc {
	for _, dll := range []string{"kernelbase.dll", "api-ms-win-core-realtime-l1-1-1.dll"} {
		p := windows.NewLazySystemDLL(dll).NewProc("QueryInterruptTime")
		if p.Find() == nil {
			return p
		}
	}
	panic("replhook: no QueryInterruptTime in kernelbase.dll or the real-time API set")
})

// sysClock is the interrupt time (QueryInterruptTime) in nanoseconds: it
// goes on while the machine sleeps, where the unbiased interrupt time
// stops.
func sysClock() int64 {
	var t uint64 // in units of 100 ns
	queryInterruptTime().Call(uintptr(unsafe.Pointer(&t)))
	return int64(t) * 100
}
