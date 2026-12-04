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
	replhook.SetStartStats = setStartStats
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

// setLease gives l the lease file f, with a reference of its own, which l
// gives back as it lets f go or closes. writeLocks is held.
func (l *writeLock) setLease(f *replhook.LeaseFile) {
	if f.Gate == 0 {
		f.Gate = csqlite.NewCommitGate(func() bool { return f.Refused() != nil })
	}
	l.mu.Lock()
	old := l.lease
	if old != f {
		f.Retain()
		l.lease = f
		// Each connection puts the commit hook on before its next
		// statement (checkReplication).
		l.replGen.Add(1)
	}
	l.mu.Unlock()
	if old != nil && old != f {
		old.Release()
	}
}

// refused is the error of a write of the program to the file of l now, nil
// when it goes: a lease ended, as its lease file says. A lease file that
// says the replicator takes no lease anymore is let go, and so are the
// commit hooks of the connections. l.mu is held.
func (l *writeLock) refused() error {
	if l.lease.Off() {
		l.lease.Release()
		l.lease = nil
		l.replGen.Add(1)
		return nil
	}
	return l.lease.Refused()
}

// probeLease gives l the lease file of its file when there is one, as a
// connection of the file opens and when another process was found to
// replicate it (probe): every process of the machine writes under the
// lease. A lease file that cannot be read refuses every write. It reads the
// file system, with no lock of the driver held.
func (l *writeLock) probeLease(path string) {
	l.mu.Lock()
	has := l.lease != nil
	l.mu.Unlock()
	if has {
		return
	}
	f, ok, err := replhook.OpenLease(path, false)
	switch {
	case err != nil:
		f = replhook.BrokenLease(path, err)
	case !ok || f.Off():
		// None, or one that says the replicator takes no lease.
		return
	}
	writeLocks.Lock()
	l.setLease(f)
	writeLocks.Unlock()
	f.Release() // l has its own
}

// gate puts the commit hook of lease on c, or takes it away for nil.
func (c *conn) gate(lease *replhook.LeaseFile) error {
	var h uintptr
	if lease != nil {
		h = lease.Gate
	}
	if err := c.c.SetCommitGate(h); err != nil {
		return err
	}
	// c reads the file in its commit hook: it keeps it mapped.
	if lease != nil {
		lease.Retain()
	}
	if c.leased != nil {
		c.leased.Release()
	}
	c.leased = lease
	return nil
}

// leaseErr is err, the error of a call on c, a connection with the commit
// hook of a lease: a COMMIT the hook refused is the error of the lease.
func (c *conn) leaseErr(err error) error {
	var e *Error
	if !errors.As(err, &e) || e.ExtendedCode() != constraintCommitHook {
		return err
	}
	f := c.leased
	if lerr := f.Refused(); lerr != nil {
		return lerr
	}
	// Renewed since the hook refused.
	return &replhook.LeaseLostError{Path: c.wl.path}
}
