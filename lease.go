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

// A file whose replicator, in this process, holds a lease of its replica
// (replica.Lease) takes writes of this process only while the lease holds:
// the gate of the lease says until when (replhook.Gate). A write is refused
// as it takes the write lock, and a transaction that began before the
// lease ended is refused as it commits, by a commit hook on each
// connection of the file in this process. Other processes are not held to
// it. A file with no lease has neither: its write lock reads one field
// more, under its mutex.

// constraintCommitHook is the extended code of a COMMIT the commit hook
// refused.
const constraintCommitHook = 531

func init() {
	replhook.SetLease = setLease
	replhook.SetStartStats = setStartStats
}

// setLease is replhook.SetLease.
func setLease(path string, g *replhook.Gate) error {
	file, err := fileOf(path)
	if err != nil {
		return err
	}
	writeLocks.Lock()
	defer writeLocks.Unlock()
	l := findWriteLock(file)
	if l == nil {
		if g == nil {
			return nil
		}
		return errors.New("sqlite: " + path + " is not open")
	}
	if g != nil && g.Handle == 0 {
		g.Handle = csqlite.NewCommitGate(func() bool { return g.Refused() != nil })
	}
	l.mu.Lock()
	if l.lease != g {
		l.lease = g
		// Each connection puts the commit hook on, or takes it away, before
		// its next statement (checkReplication).
		l.replGen.Add(1)
	}
	l.mu.Unlock()
	return nil
}

// gate puts the commit hook of the gate g on c, or takes it away for nil.
func (c *conn) gate(g *replhook.Gate) error {
	var h uintptr
	if g != nil {
		h = g.Handle
	}
	if err := c.c.SetCommitGate(h); err != nil {
		return err
	}
	c.leased = g
	return nil
}

// leaseErr is err, the error of a call on c, a connection with the commit
// hook of a lease: a COMMIT the hook refused is the error of the lease.
func (c *conn) leaseErr(err error) error {
	var e *Error
	if !errors.As(err, &e) || e.ExtendedCode() != constraintCommitHook {
		return err
	}
	if lerr := c.leased.Refused(); lerr != nil {
		return lerr
	}
	// Renewed since the hook refused.
	return &replhook.LeaseLostError{Path: c.wl.path}
}
