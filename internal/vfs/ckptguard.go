// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package vfs

// walCkptLock is WAL_CKPT_LOCK, the slot of the wal-index every checkpoint
// takes exclusive first, alone. The recovery of the wal-index takes it with
// the slot after it.
const walCkptLock = 1

// CheckpointGuard, when set, is asked before a connection takes the
// checkpoint lock of the WAL of the database name alone, as every
// checkpoint does before it copies a frame: with ok false the lock is
// refused, and the checkpoint fails with SQLITE_BUSY having copied
// nothing. done, when not nil, runs once the connection lets the lock go.
// It is the one place every checkpoint of the process passes: automatic,
// PRAGMA wal_checkpoint, the C API, through an attached database. Package
// sqlite sets it before any file opens.
var CheckpointGuard func(name string) (done func(), ok bool)

// ShmLock locks or unlocks n slots of the wal-index from offset, as the
// xShmLock of os_unix and os_win (shmLock), and asks CheckpointGuard
// first for the checkpoint lock.
func (f *File) ShmLock(offset, n, flags int) int {
	if f.shm == nil || offset != walCkptLock || n != 1 {
		return f.shmLock(offset, n, flags)
	}
	if flags&ShmUnlock != 0 {
		rc := f.shmLock(offset, n, flags)
		f.ckptLetGo()
		return rc
	}
	if flags&ShmExclusive == 0 || CheckpointGuard == nil {
		return f.shmLock(offset, n, flags)
	}
	done, ok := CheckpointGuard(f.path)
	if !ok {
		return Busy
	}
	rc := f.shmLock(offset, n, flags)
	if rc != OK {
		if done != nil {
			done()
		}
		return rc
	}
	f.ckptDone = done
	return rc
}

// ckptLetGo runs what CheckpointGuard gave for the checkpoint lock the
// File held.
func (f *File) ckptLetGo() {
	if done := f.ckptDone; done != nil {
		f.ckptDone = nil
		done()
	}
}
