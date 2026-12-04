// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// Package replhook gives the replicator (replica/internal/capture) what it
// needs of the driver and the driver does not offer its users. Package
// sqlite fills it in as it is initialized.
package replhook

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// WALWait is how long a checkpoint that starts the WAL over, once it is
// past the limit of a connection, waits for the readers: by the driver for
// a file that is not replicated, by the replicator for one that is.
const WALWait = 100 * time.Millisecond

// AttachOpen makes the database file path ready for replication, for
// every connection the driver has open to it and opens from then on: no
// automatic checkpoints, and the PRAGMAs that would checkpoint refused
// (csqlite.Conn.SetGuard). The file must exist. It is found by what it is,
// so a connection that names it another way (case, a short windows name) is
// covered too.
//
// It takes the file's write lock as a writer does, waiting until ctx is
// done, so that every commit of this process to the file comes before it or
// after it, and holding the lock: it fails when the file is attached
// already, or attached to a connection of the process (ATTACH), or when a
// statement of this process wrote to it since the driver opened it, while
// it was not attached (an error under ErrWritten), a PRAGMA of a DSN run as
// a connection opens aside. Then it attaches the file: a connection open
// now sets itself up before its next statement, one opened later as it
// opens. It runs held, and gives the lock back. When held fails, the file is
// detached again and its error returned. A statement that started before
// may still checkpoint once: the WAL then goes on in a way the replicator
// did not see. detach ends it: each connection is as before from its next
// statement on.
//
// committed, if not nil, is called each time a connection of the driver that
// held the file's write lock ends its transaction, before the lock goes to
// the next writer, with the frames in the WAL as it is then and a number
// that changes each time the WAL starts over (csqlite.Conn.WALNow). A
// connection that never read the WAL does not call it: it wrote nothing
// there. It runs on the writer's goroutine and holds the lock meanwhile: the
// writers of the file wait for it, and it must not take the lock (Lock).
// limit is the length of the WAL in bytes past which that connection wants
// it started over, 0 for never (its _wal_limit): on an attached file the
// driver leaves that to committed.
var AttachOpen func(ctx context.Context, path string, committed func(frames, salt uint32, limit int64), held func() error) (detach func(), err error)

// ErrWritten is under the error of AttachOpen when a statement of this
// process wrote to the file before it.
var ErrWritten = errors.New("sqlite: written before replication started")

// Bind is what package replica gets from a connection of a database/sql
// pool (sql.Conn.Raw): the database file, as SQLite names it, and onClose,
// which makes f run as the pool closes (DB.Close calls the Close of its
// connector) until remove. It fails for a connection of another driver,
// and for a database in memory, temporary, open read-only or not in WAL
// mode.
var Bind func(driverConn any) (path string, onClose func(f func() error) (remove func()), err error)

// Lock takes the driver's write lock of an attached file, as a writer does,
// waiting until ctx is done: until unlock, no connection of this process
// writes to the file.
var Lock func(ctx context.Context, path string) (unlock func(), err error)

// TryLock takes the driver's write lock of an attached file only if no one
// holds it: ok is false when a writer does.
var TryLock func(path string) (unlock func(), ok bool, err error)

// Stats is how replication of a file stands, for sqlite.Stats, as
// replica.State says: the phase, the process that uploads, the newest state
// in the replica and its time, how long the oldest staged commit not
// uploaded has waited, the bytes staged and not uploaded, what keeps the
// replica behind ("" when nothing does), the lease, and the restores and
// full copies since Start.
type Stats struct {
	Phase         string
	Replicator    int
	LatestTXID    uint64
	LatestTime    time.Time
	Lag           time.Duration
	Pending       int64
	Err           string
	LeaseHolder   string
	LeaseRenewed  time.Duration
	LeaseRefusing bool
	Restores      int64
	LastRestore   time.Time
	FullCopies    int64
	LastFullCopy  time.Time
}

// SetStats gives the driver the function it calls for the Stats of the
// file path, attached or followed, from any goroutine, until the file is
// neither. The function must return soon and take no lock a write holds.
// SetStats fails when the file is neither.
var SetStats func(path string, stats func() Stats) error

// LockFile is the lock of the staging of the database file db, which the
// process that replicates db holds (an flock on unix, LockFileEx on
// windows): <db>-replica/lock. The lock goes with the process.
func LockFile(db string) string {
	return filepath.Join(db+"-replica", "lock")
}

// Held says another process holds the lock of the staging of the database
// file db, LockFile(db): it replicates db. It takes a shared lock of the
// file for a moment, so a process that tries to take the lock just then
// fails, and tries again. It creates nothing. A lock file that is not
// there is held by no one, and one this process cannot open, such as one
// of another user, is held: the process that holds it may be uploading.
func Held(db string) bool {
	f, err := os.Open(LockFile(db))
	if err != nil {
		return !NoLock(err)
	}
	defer f.Close()
	return heldFile(f)
}

// Follow sets the database file path up as a file another process
// replicates, for every connection the driver has open to it and opens
// from then on, until unfollow: no automatic checkpoints, and the PRAGMAs
// that would checkpoint refused, as AttachOpen does, so that the frames of
// this process stay in the WAL for the process that stages them. It takes
// the file's write lock as a writer does, waiting until ctx is done, and
// fails as AttachOpen does when a statement of this process wrote to the
// file before (ErrWritten), or the file is attached to a connection
// (ATTACH). AttachOpen may come while it follows, when this process takes
// over.
var Follow func(ctx context.Context, path string) (unfollow func(), err error)

// LastCommit is the WAL of the database file path as the last writer of
// this process that gave the file's write lock back saw it: its length in
// frames, and its salt (csqlite.Conn.WALNow). ok is false when no writer
// of this process did while the driver had the file open.
var LastCommit func(path string) (frames, salt uint32, ok bool)

// NoLock says err, of opening LockFile, means there is no lock file: no
// process replicates the database. Any other error does not tell.
func NoLock(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}
