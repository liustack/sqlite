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
// runs: for writing when writable, else read-only.
func mapLease(name string, writable bool) (words *[leaseSize / 8]int64, unmap func(), err error) {
	flag, page, view := os.O_RDONLY, uint32(windows.PAGE_READONLY), uint32(windows.FILE_MAP_READ)
	if writable {
		flag, page, view = os.O_RDWR, windows.PAGE_READWRITE, windows.FILE_MAP_WRITE
	}
	f, err := os.OpenFile(name, flag, 0)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	m, err := windows.CreateFileMapping(windows.Handle(f.Fd()), nil, page, 0, leaseSize, nil)
	if err != nil {
		return nil, nil, os.NewSyscallError("CreateFileMapping", err)
	}
	defer windows.CloseHandle(m)
	addr, err := windows.MapViewOfFile(m, view, 0, 0, leaseSize)
	if err != nil {
		return nil, nil, os.NewSyscallError("MapViewOfFile", err)
	}
	// Memory of the system, which the GC neither scans nor moves.
	return (*[leaseSize / 8]int64)(*(*unsafe.Pointer)(unsafe.Pointer(&addr))), func() { windows.UnmapViewOfFile(addr) }, nil
}
