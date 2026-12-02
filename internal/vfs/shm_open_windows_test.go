// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build windows && (amd64 || arm64)

package vfs

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// The -shm cannot be written: it opens for reading only, as in os_win.
func TestShmOpenReadOnlyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db-shm")
	if err := os.WriteFile(path, make([]byte, 32768), 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(path, 0o644) })
	h, ro, rc := openShmHandle(path, false)
	if rc != OK {
		t.Fatalf("openShmHandle = %d", rc)
	}
	windows.CloseHandle(h)
	if !ro {
		t.Error("a -shm that cannot be written opened for writing")
	}
}

// The -shm is being deleted while another program has it open, and that
// program lets go of it after the open for writing, which a file being
// deleted refuses, and before the open for reading, which then makes a new
// file. That file can be written: the -shm is not read-only.
func TestShmOpenWhileItIsDeleted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db-shm")
	if err := os.WriteFile(path, make([]byte, 32768), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	holder, err := windows.CreateFile(p, windows.DELETE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	del := byte(1)
	if err := windows.SetFileInformationByHandle(holder, windows.FileDispositionInfo, &del, 1); err != nil {
		windows.CloseHandle(holder)
		t.Fatal(err)
	}
	beforeShmReadOnlyOpenForTest = func() {
		if holder != windows.InvalidHandle {
			windows.CloseHandle(holder)
			holder = windows.InvalidHandle
		}
	}
	t.Cleanup(func() {
		beforeShmReadOnlyOpenForTest = nil
		if holder != windows.InvalidHandle {
			windows.CloseHandle(holder)
		}
	})

	h, ro, rc := openShmHandle(path, false)
	if rc != OK {
		t.Fatalf("openShmHandle = %d", rc)
	}
	windows.CloseHandle(h)
	if holder != windows.InvalidHandle {
		t.Fatal("the open for writing did not fail on the -shm being deleted")
	}
	if ro {
		t.Error("the -shm opened for reading only")
	}
}
