// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"errors"

	"github.com/liustack/sqlite/internal/csqlite"
	"github.com/liustack/sqlite/internal/replhook"
)

// A file whose replicator takes a lease of its replica (replica.Lease)
// takes writes only while the machine holds the lease: the lease file
// beside it says until when (replhook.LeaseFile). A write is refused as it
// takes the write lock, and a transaction that began before the lease
// ended is refused as it commits, by a commit hook on each connection of
// the file. A file with no lease has neither: its write lock reads one
// field more, under its mutex.

// constraintCommitHook is the extended code of a COMMIT the commit hook
// refused.
const constraintCommitHook = 531

func init() {
	replhook.SetLease = setLease
}

// setLease is replhook.SetLease.
func setLease(path string, f *replhook.LeaseFile) error {
	file, err := fileOf(path)
	if err != nil {
		return err
	}
	writeLocks.Lock()
	defer writeLocks.Unlock()
	l := findWriteLock(file)
	if l == nil {
		return errors.New("sqlite: " + path + " is not open")
	}
	l.setLease(f)
	return nil
}

// setLease gives l the lease file f. writeLocks is held.
func (l *writeLock) setLease(f *replhook.LeaseFile) {
	if f.Gate == 0 {
		f.Gate = csqlite.NewCommitGate(func() bool { return f.Refused() != nil })
	}
	l.mu.Lock()
	if l.lease != f {
		l.lease = f
		// Each connection puts the commit hook on before its next
		// statement (checkReplication).
		l.replGen.Add(1)
	}
	l.mu.Unlock()
}

// probeLease gives l the lease file of its file, if there is one, once
// another process was found to replicate it (probe). It reads the file
// system, with no lock of the driver held.
func (l *writeLock) probeLease(path string) {
	l.mu.Lock()
	has := l.lease != nil
	l.mu.Unlock()
	if has {
		return
	}
	f, ok, err := replhook.OpenLease(path, false)
	if err != nil || !ok {
		// A lease file that cannot be read: the replicator's commit hook
		// is all there is. One that is not there yet is found at the next
		// look.
		return
	}
	writeLocks.Lock()
	l.setLease(f)
	writeLocks.Unlock()
}

// gate puts the commit hook of the lease of its file on c, or takes it
// away, as lease says.
func (c *conn) gate(lease *replhook.LeaseFile) error {
	var h uintptr
	if lease != nil {
		h = lease.Gate
	}
	if err := c.c.SetCommitGate(h); err != nil {
		return err
	}
	c.gated = lease != nil
	return nil
}

// leaseErr is err, the error of a call on c, a connection with the commit
// hook of a lease: a COMMIT the hook refused is the error of the lease.
func (c *conn) leaseErr(err error) error {
	var e *Error
	if !errors.As(err, &e) || e.ExtendedCode() != constraintCommitHook {
		return err
	}
	c.wl.mu.Lock()
	f := c.wl.lease
	c.wl.mu.Unlock()
	if f == nil {
		return err
	}
	if lerr := f.Refused(); lerr != nil {
		return lerr
	}
	// Renewed since the hook refused.
	return &replhook.LeaseLostError{Path: c.wl.path}
}
