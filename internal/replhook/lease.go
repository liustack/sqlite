// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replhook

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// Clock is the clock the lease of a replica is measured on, in
// nanoseconds: one clock of the whole machine that goes on while the
// machine sleeps, so that every process of the machine reads the same
// value and a holder that slept knows it slept. It never compares with
// another machine's.
func Clock() int64 { return sysClock() + clockSkew.Load() }

// clockSkew is what tests add to Clock (SetClockSkew).
var clockSkew atomic.Int64

// SetClockSkew moves Clock on by d from now on, for tests: a lease of 30
// seconds ends without waiting for them.
func SetClockSkew(d time.Duration) { clockSkew.Store(int64(d)) }

// ClockSkew is what SetClockSkew set.
func ClockSkew() time.Duration { return time.Duration(clockSkew.Load()) }

// ErrLeaseLost is under the error of a write to a database whose machine
// does not hold the lease of its replica now (replica.Lease).
var ErrLeaseLost = errors.New("replica: this machine does not hold the lease of the replica")

// A LeaseLostError is the error of a write refused because this machine
// does not hold the lease of the replica of the database now.
// errors.Is(err, ErrLeaseLost) holds.
type LeaseLostError struct {
	Path  string        // the database
	Since time.Duration // since the last renewal that went through, 0 when none did
	Taken bool          // another machine took the lease: writes stay refused
}

func (e *LeaseLostError) Error() string {
	switch {
	case e.Taken:
		return fmt.Sprintf("%v: writes to %s are refused for good: another machine took the lease of its replica (start the program again to wait for it)", ErrLeaseLost, e.Path)
	case e.Since > 0:
		return fmt.Sprintf("%v: writes to %s are refused: the lease of its replica was last renewed %s ago, and goes to another machine 30s after that", ErrLeaseLost, e.Path, e.Since.Round(time.Second))
	}
	return fmt.Sprintf("%v: writes to %s are refused: no process of this machine holds the lease of its replica now", ErrLeaseLost, e.Path)
}

func (e *LeaseLostError) Unwrap() error { return ErrLeaseLost }

// LeaseFileName is the file that tells the processes of the machine until
// when the database db may be written under the lease of its replica:
// <db>-replica/lease. It is there only while a replicator of the database
// takes a lease.
func LeaseFileName(db string) string { return filepath.Join(db+"-replica", "lease") }

// leaseSize is the size of the lease file: words of 8 bytes, the first four
// used.
const leaseSize = 64

// The words of the lease file.
const (
	wordDeadline   = iota // Clock until which writes go, 0 for none
	wordGeneration        // of the lease, as lock.json says
	wordRenewed           // Clock as the last renewal that went through was sent, 0 for none
	wordFlags             // leaseTaken
)

// leaseTaken says another machine took the lease: writes stay refused.
const leaseTaken = 1

// noLease is the deadline of a database whose replicator takes no lease
// (anymore): writes are never refused for it.
const noLease = math.MaxInt64

// A LeaseFile is the lease file of a database mapped into memory, which
// every process of the machine reads as it writes, and the replicator that
// holds the lock of the staging writes. One process maps a file once, and
// keeps it while it runs.
type LeaseFile struct {
	db    string
	words *[leaseSize / 8]int64
	// Gate is what the driver keeps for the file (its commit hook): set
	// once, by the driver.
	Gate uintptr
}

// The lease files this process mapped, by file.
var leases struct {
	sync.Mutex
	files []mappedLease
}

type mappedLease struct {
	file os.FileInfo
	f    *LeaseFile
}

// OpenLease is the lease file of the database db, mapped: ok is false
// while there is none whole. create makes it when it is not there, as the
// replicator does, with no deadline.
func OpenLease(db string, create bool) (f *LeaseFile, ok bool, err error) {
	name := LeaseFileName(db)
	st, err := os.Stat(name)
	if errors.Is(err, os.ErrNotExist) && create {
		if err := createLease(name); err != nil {
			return nil, false, err
		}
		st, err = os.Stat(name)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		return nil, false, err
	}
	if st.Size() < leaseSize {
		return nil, false, nil
	}
	leases.Lock()
	defer leases.Unlock()
	for _, m := range leases.files {
		if os.SameFile(m.file, st) {
			return m.f, true, nil
		}
	}
	words, err := mapLease(name)
	if err != nil {
		return nil, false, err
	}
	f = &LeaseFile{db: db, words: words}
	leases.files = append(leases.files, mappedLease{st, f})
	return f, true, nil
}

// createLease makes the lease file name whole, under a name of its own
// first: a process never maps a file shorter than leaseSize.
func createLease(name string) error {
	tmp := name + ".new"
	if err := os.WriteFile(tmp, make([]byte, leaseSize), 0o644); err != nil {
		return err
	}
	if _, err := os.Stat(name); err == nil {
		// Made meanwhile: the one that is there stays, as processes may
		// have it mapped.
		return os.Remove(tmp)
	}
	return os.Rename(tmp, name)
}

// RemoveLease ends the lease file of the database db, when a replicator
// takes no lease: the processes that mapped it never refuse a write for it
// again, and it is removed.
func RemoveLease(db string) error {
	f, ok, err := OpenLease(db, false)
	if err != nil || !ok {
		return err
	}
	atomic.StoreInt64(&f.words[wordDeadline], noLease)
	err = os.Remove(LeaseFileName(db))
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return err
}

// Set writes how the lease stands: writes go until the Clock deadline (0
// for none), under generation, renewed is the Clock of the last renewal
// sent that went through, and taken says another machine took it.
func (f *LeaseFile) Set(deadline, generation, renewed int64, taken bool) {
	flags := int64(0)
	if taken {
		flags = leaseTaken
		deadline = 0
	}
	atomic.StoreInt64(&f.words[wordGeneration], generation)
	atomic.StoreInt64(&f.words[wordRenewed], renewed)
	atomic.StoreInt64(&f.words[wordFlags], flags)
	atomic.StoreInt64(&f.words[wordDeadline], deadline)
}

// Read is what Set wrote.
func (f *LeaseFile) Read() (deadline, generation, renewed int64, taken bool) {
	return atomic.LoadInt64(&f.words[wordDeadline]), atomic.LoadInt64(&f.words[wordGeneration]),
		atomic.LoadInt64(&f.words[wordRenewed]), atomic.LoadInt64(&f.words[wordFlags])&leaseTaken != 0
}

// Refused is the error of a write to the database now: nil before the
// deadline, else a *LeaseLostError. It reads one word and the clock.
func (f *LeaseFile) Refused() error {
	d := atomic.LoadInt64(&f.words[wordDeadline])
	if d == noLease {
		return nil
	}
	now := Clock()
	if d != 0 && now < d {
		return nil
	}
	_, _, renewed, taken := f.Read()
	e := &LeaseLostError{Path: f.db, Taken: taken}
	if renewed > 0 && !taken {
		e.Since = time.Duration(now - renewed)
	}
	return e
}

// SetLease gives the driver the lease file of the database path, which the
// replicator of this process or of another process of the machine holds a
// lease for: from then on a write to it is refused, at the write lock and
// at its commit, once the lease file says so. The file must be open in the
// driver (attached, followed, or with a connection).
var SetLease func(path string, f *LeaseFile) error
