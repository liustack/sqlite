// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replhook

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
	// Err is why the lease file of the database could not be read, nil when
	// it could.
	Err error
}

func (e *LeaseLostError) Error() string {
	switch {
	case e.Err != nil:
		return fmt.Sprintf("%v: writes to %s are refused: its lease file %s cannot be read: %v", ErrLeaseLost, e.Path, LeaseFileName(e.Path), e.Err)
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

// leaseSize is the size of the lease file: words of 8 bytes, the first five
// used.
const leaseSize = 64

// The words of the lease file.
const (
	wordDeadline   = iota // Clock until which writes go, 0 for none
	wordGeneration        // of the lease, as lock.json says
	wordRenewed           // Clock as the last renewal that went through was sent, 0 for none
	wordFlags             // leaseTaken
	wordBoot              // the boot of the machine (BootID) the Clock values are of
)

// leaseTaken says another machine took the lease: writes stay refused.
const leaseTaken = 1

// noLease is the deadline of a database whose replicator takes no lease
// (anymore): writes are never refused for it.
const noLease = math.MaxInt64

// A LeaseFile is the lease file of a database mapped into memory, which
// every process of the machine reads as it writes, and the replicator that
// holds the lock of the staging writes. One process maps a file once, for
// as long as something of it uses the file: each OpenLease and Retain
// takes a reference, which Release gives back, and the last one unmaps
// it, so that windows lets the file be deleted.
type LeaseFile struct {
	db string
	// words is the mapped file, or a copy that says nothing holds once it
	// was unmapped (Release).
	words atomic.Pointer[[leaseSize / 8]int64]
	// broken, when not nil, is why the lease file could not be read:
	// every write is refused.
	broken error
	// m is the mapping, nil for a broken file or once unmapped. Guarded
	// by leases.
	m *mappedLease
	// Gate is what the driver keeps for the file (its commit hook): set
	// once, by the driver.
	Gate uintptr
}

// The lease files this process has mapped, by file and by access.
var leases struct {
	sync.Mutex
	files []*mappedLease
}

type mappedLease struct {
	file     os.FileInfo
	writable bool
	f        *LeaseFile
	refs     int
	unmap    func()
}

// OpenLease is the lease file of the database db, mapped, with a reference
// the caller gives back with Release: ok is false while there is none.
// create opens it for writing, as the replicator does, and makes it when it
// is not there, with no deadline and the mode of the database, so that each
// process that can write the database reads it. A process that only reads
// it maps it read-only.
func OpenLease(db string, create bool) (f *LeaseFile, ok bool, err error) {
	name := LeaseFileName(db)
	st, err := os.Stat(name)
	if create && (errors.Is(err, os.ErrNotExist) || err == nil && st.Size() < leaseSize) {
		if err := createLease(db, name, err == nil); err != nil {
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
		// Being made, as createLease does not: none yet.
		return nil, false, nil
	}
	leases.Lock()
	defer leases.Unlock()
	for _, m := range leases.files {
		if m.writable == create && os.SameFile(m.file, st) {
			m.refs++
			return m.f, true, nil
		}
	}
	words, unmap, err := mapLease(name, create)
	if err != nil {
		return nil, false, err
	}
	m := &mappedLease{file: st, writable: create, refs: 1, unmap: unmap}
	m.f = &LeaseFile{db: db, m: m}
	m.f.words.Store(words)
	leases.files = append(leases.files, m)
	return m.f, true, nil
}

// Retain takes one more reference to f.
func (f *LeaseFile) Retain() {
	leases.Lock()
	defer leases.Unlock()
	if f.m != nil {
		f.m.refs++
	}
}

// Release gives back a reference to f: the last one unmaps it. Nothing
// reads f after it gave its reference back.
func (f *LeaseFile) Release() {
	leases.Lock()
	defer leases.Unlock()
	m := f.m
	if m == nil {
		return
	}
	if m.refs--; m.refs > 0 {
		return
	}
	leases.files = slices.DeleteFunc(leases.files, func(x *mappedLease) bool { return x == m })
	f.m = nil
	f.words.Store(new([leaseSize / 8]int64))
	m.unmap()
}

// BrokenLease is a lease file of the database db that could not be read,
// for err: it refuses every write.
func BrokenLease(db string, err error) *LeaseFile {
	f := &LeaseFile{db: db, broken: err}
	f.words.Store(new([leaseSize / 8]int64))
	return f
}

// Mapped says this process has the lease file of the database db mapped.
func Mapped(db string) bool {
	st, err := os.Stat(LeaseFileName(db))
	if err != nil {
		return false
	}
	leases.Lock()
	defer leases.Unlock()
	for _, m := range leases.files {
		if os.SameFile(m.file, st) {
			return true
		}
	}
	return false
}

// createLease makes the lease file name of the database db whole, under a
// name of its own first, with the mode of the database: a process never
// maps a file shorter than leaseSize. A short file there (short says so)
// was left half made, and is replaced.
func createLease(db, name string, short bool) error {
	mode := os.FileMode(0o644)
	if st, err := os.Stat(db); err == nil {
		mode = st.Mode().Perm()
	}
	tmp := name + ".new"
	if err := os.WriteFile(tmp, make([]byte, leaseSize), mode); err != nil {
		return err
	}
	// WriteFile takes the umask off the mode.
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	if _, err := os.Stat(name); err == nil && !short {
		// Made meanwhile: the one that is there stays, as processes may
		// have it mapped.
		return os.Remove(tmp)
	}
	return os.Rename(tmp, name)
}

// RemoveLease ends the lease file of the database db, when a replicator
// takes no lease: the processes that mapped it never refuse a write for it
// again, and it is removed. It writes the file with no mapping of its own,
// which windows would not let it remove. Where another process has it
// mapped, windows refuses the removal: the file stays, saying no lease.
func RemoveLease(db string) error {
	name := LeaseFileName(db)
	file, err := os.OpenFile(name, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	var b [8]byte
	binary.NativeEndian.PutUint64(b[:], noLease)
	_, err = file.WriteAt(b[:], wordDeadline*8)
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	err = os.Remove(name)
	if errors.Is(err, os.ErrNotExist) || err != nil && runtime.GOOS == "windows" {
		err = nil
	}
	return err
}

// Set writes how the lease stands: writes go until the Clock deadline (0
// for none), under generation, renewed is the Clock of the last renewal
// sent that went through, and taken says another machine took it. The
// values are of this boot of the machine.
func (f *LeaseFile) Set(deadline, generation, renewed int64, taken bool) {
	w := f.words.Load()
	flags := int64(0)
	if taken {
		flags = leaseTaken
		deadline = 0
	}
	atomic.StoreInt64(&w[wordDeadline], 0)
	atomic.StoreInt64(&w[wordBoot], BootID())
	atomic.StoreInt64(&w[wordGeneration], generation)
	atomic.StoreInt64(&w[wordRenewed], renewed)
	atomic.StoreInt64(&w[wordFlags], flags)
	atomic.StoreInt64(&w[wordDeadline], deadline)
}

// Read is what Set wrote.
func (f *LeaseFile) Read() (deadline, generation, renewed int64, taken bool) {
	w := f.words.Load()
	return atomic.LoadInt64(&w[wordDeadline]), atomic.LoadInt64(&w[wordGeneration]),
		atomic.LoadInt64(&w[wordRenewed]), atomic.LoadInt64(&w[wordFlags])&leaseTaken != 0
}

// Off says the replicator takes no lease anymore (RemoveLease).
func (f *LeaseFile) Off() bool {
	return f.broken == nil && atomic.LoadInt64(&f.words.Load()[wordDeadline]) == noLease
}

// Boot is the boot the values of the file are of, and SetBoot sets it, for
// tests.
func (f *LeaseFile) Boot() int64     { return atomic.LoadInt64(&f.words.Load()[wordBoot]) }
func (f *LeaseFile) SetBoot(b int64) { atomic.StoreInt64(&f.words.Load()[wordBoot], b) }

// Refused is the error of a write to the database now: nil before the
// deadline, else a *LeaseLostError. A deadline of another boot of the
// machine, or of another clock (a time namespace), has ended. It reads two
// words and the clock.
func (f *LeaseFile) Refused() error {
	if f.broken != nil {
		return &LeaseLostError{Path: f.db, Err: f.broken}
	}
	w := f.words.Load()
	d := atomic.LoadInt64(&w[wordDeadline])
	if d == noLease {
		return nil
	}
	now := Clock()
	if d != 0 && now < d && atomic.LoadInt64(&w[wordBoot]) == BootID() {
		return nil
	}
	_, _, renewed, taken := f.Read()
	e := &LeaseLostError{Path: f.db, Taken: taken}
	if renewed > 0 && !taken && atomic.LoadInt64(&w[wordBoot]) == BootID() {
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
