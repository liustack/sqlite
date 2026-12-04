// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build !windows

package replhook

import (
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// mapLease maps the lease file name, shared, for as long as the process
// runs: for writing when writable, else read-only.
func mapLease(name string, writable bool) (words *[leaseSize / 8]int64, unmap func(), err error) {
	flag, prot := os.O_RDONLY, unix.PROT_READ
	if writable {
		flag, prot = os.O_RDWR, unix.PROT_READ|unix.PROT_WRITE
	}
	f, err := os.OpenFile(name, flag, 0)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	b, err := unix.Mmap(int(f.Fd()), 0, leaseSize, prot, unix.MAP_SHARED)
	if err != nil {
		return nil, nil, err
	}
	return (*[leaseSize / 8]int64)(unsafe.Pointer(&b[0])), func() { unix.Munmap(b) }, nil
}
