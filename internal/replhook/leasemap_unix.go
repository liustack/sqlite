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
// runs.
func mapLease(name string) (*[leaseSize / 8]int64, error) {
	f, err := os.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := unix.Mmap(int(f.Fd()), 0, leaseSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return nil, err
	}
	return (*[leaseSize / 8]int64)(unsafe.Pointer(&b[0])), nil
}
