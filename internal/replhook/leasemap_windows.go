// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replhook

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// mapLease maps the lease file name, shared, for as long as the process
// runs.
func mapLease(name string) (*[leaseSize / 8]int64, error) {
	f, err := os.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	m, err := windows.CreateFileMapping(windows.Handle(f.Fd()), nil, windows.PAGE_READWRITE, 0, leaseSize, nil)
	if err != nil {
		return nil, os.NewSyscallError("CreateFileMapping", err)
	}
	defer windows.CloseHandle(m)
	addr, err := windows.MapViewOfFile(m, windows.FILE_MAP_WRITE, 0, 0, leaseSize)
	if err != nil {
		return nil, os.NewSyscallError("MapViewOfFile", err)
	}
	// Memory of the system, which the GC neither scans nor moves.
	return (*[leaseSize / 8]int64)(*(*unsafe.Pointer)(unsafe.Pointer(&addr))), nil
}
