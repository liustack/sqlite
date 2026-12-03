// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/liustack/sqlite/internal/replhook"
)

func init() {
	replhook.AttachOpen = attachOpen
	replhook.Bind = bind
	replhook.Lock = lockFile
	replhook.TryLock = tryLockFile
	replhook.SetStats = setReplicaStats
}

// attachOpen is replhook.AttachOpen.
func attachOpen(ctx context.Context, path string, committed func(frames, salt uint32, limit int64), held func() error) (detach func(), err error) {
	file, err := fileOf(path)
	if err != nil {
		return nil, err
	}
	writeLocks.Lock()
	l := findWriteLock(file)
	if l == nil {
		l = newWriteLock(file, path)
	}
	// The reference of the attachment, taken now so that the lock stays
	// while it is waited for.
	l.refs++
	writeLocks.Unlock()
	if err := l.acquire(ctx, math.MaxInt64); err != nil {
		closeWriteLock(l, nil)
		return nil, err
	}
	// Every commit of this process to the file is before this hold or after
	// it, and so are the checkpoints the driver runs.
	writeLocks.Lock()
	l.mu.Lock()
	switch {
	case l.attached:
		err = errors.New("sqlite: " + path + " is replicated already")
	case l.attachRefs > 0:
		err = errors.New("sqlite: " + path + " is attached to a connection (ATTACH): writes through it would not be replicated")
	case l.wrote:
		err = fmt.Errorf("%w: %s", replhook.ErrWritten, path)
	default:
		l.attached, l.replOn = true, true
		if committed != nil {
			l.committed.Store(&committed)
		}
		l.replGen.Add(1)
	}
	l.mu.Unlock()
	writeLocks.Unlock()
	if err != nil {
		l.release(nil)
		closeWriteLock(l, nil)
		return nil, err
	}
	if held != nil {
		if err := held(); err != nil {
			// Detached before the writers that wait go on: what they
			// write is not replicated.
			l.unattach()
			l.release(nil)
			closeWriteLock(l, nil)
			return nil, err
		}
	}
	l.release(nil)
	return l.detacher(), nil
}

// detacher is the detach of replhook.AttachOpen for l, attached.
func (l *writeLock) detacher() func() {
	return func() {
		l.unattach()
		closeWriteLock(l, nil)
	}
}

// unattach ends the replication of l. The connections open then set
// themselves up as before it before their next statement.
func (l *writeLock) unattach() {
	writeLocks.Lock()
	l.mu.Lock()
	l.attached, l.replOn = false, false
	l.replGen.Add(1)
	l.mu.Unlock()
	l.committed.Store(nil)
	l.n.replica.Store(nil)
	writeLocks.Unlock()
}

// checkReplication sets c up for the replication of its file as it is now,
// when that changed since c last did (writeLock.replGen): before each
// statement, at the cost of one atomic load when nothing changed. A
// connection opened before replication started gets no automatic
// checkpoints and refuses the PRAGMAs that would checkpoint from its next
// statement on, as one opened after it (setUp), and back after it ended.
// What a statement that started before does is the replicator's to find
// (replica/internal/capture).
func (c *conn) checkReplication() error {
	if c.wl == nil || c.wl.replGen.Load() == c.replGen {
		return nil
	}
	l := c.wl
	l.mu.Lock()
	on, gen := l.replOn, l.replGen.Load()
	l.mu.Unlock()
	if on != c.replicated {
		if err := c.replicate(on); err != nil {
			return err
		}
	}
	c.replGen = gen
	return nil
}

// replicate sets c up for replication of its file, or back as before it.
// SetGuard expires the statements of c, so that one prepared before is
// prepared again, and refused if it is guarded.
func (c *conn) replicate(on bool) error {
	if on {
		was, err := pragmaInt(c.c, "wal_autocheckpoint")
		if err != nil {
			return err
		}
		// The replicator runs every checkpoint, after it has read the
		// frames, also against the PRAGMAs of the connector.
		if err := c.c.Exec("PRAGMA wal_autocheckpoint=0"); err != nil {
			return err
		}
		c.walWas = was
		c.c.SetGuard(true)
	} else {
		c.c.SetGuard(false)
		if err := c.c.Exec("PRAGMA wal_autocheckpoint=" + strconv.FormatInt(c.walWas, 10)); err != nil {
			return err
		}
	}
	c.replicated = on
	c.takeCheckpoints()
	return nil
}

// noteWAL notes the WAL as c takes the write lock, while the file is not
// known to be written (walMoved). Once it is, or while c is set up for
// replication, it runs nothing.
func (c *conn) noteWAL() {
	if c.wl == nil || c.replicated || c.wl.wroteSet.Load() {
		return
	}
	c.holdFrames, c.holdSalt, c.holdOK = c.c.WALNow()
}

// walMoved says the WAL, of frames frames and salt salt now, is not as it
// was when c took the write lock l (noteWAL): c wrote to the file. When c
// had not read the WAL then, it is compared with the WAL as the last writer
// of the process left it, and with none, any frame counts. That last guess
// can take a write that changed nothing, in a WAL another process left, for
// a write. l.mu is held.
func (c *conn) walMoved(l *writeLock, frames, salt uint32) bool {
	switch {
	case c.holdOK:
		return frames != c.holdFrames || salt != c.holdSalt
	case l.walKnown:
		return int64(frames) != l.walLast || salt != l.walLastSalt
	}
	return frames > 0
}

// bind is replhook.Bind.
func bind(driverConn any) (path string, onClose func(f func() error) (remove func()), err error) {
	c, ok := driverConn.(*conn)
	if !ok {
		return "", nil, errors.New("sqlite: not a connection of this driver: a database opened with sqlite.Open, or sql.Open(\"sqlite\", ...), can be replicated")
	}
	if c.wl == nil {
		return "", nil, errors.New("sqlite: a database in memory or temporary cannot be replicated")
	}
	if c.c.ReadOnly() {
		return "", nil, errors.New("sqlite: " + c.c.Filename("main") + " is open read-only: it cannot be replicated")
	}
	// The replicator follows the WAL, and the driver sees a write before
	// replication by the WAL too. Read on the connection: PRAGMA
	// journal_mode through the pool would wait for the write lock.
	mode, err := c.journalMode()
	if err != nil {
		return "", nil, err
	}
	if !strings.EqualFold(mode, "wal") {
		return "", nil, fmt.Errorf("sqlite: %s is in journal mode %s: replication needs WAL mode, which sqlite.Open and sql.Open choose unless the DSN names a journal mode", c.c.Filename("main"), mode)
	}
	return c.c.Filename("main"), c.connector.onClose, nil
}

// attachment is a file attached to a connection (ATTACH), and the reference
// to its write lock, which replhook.AttachOpen refuses.
type attachment struct {
	schema, name string
	l            *writeLock
}

// syncAttached brings c.attached in line with the files attached to c,
// after each statement that changes the connection, failed or not. A file
// attached anew takes a reference to its write lock, so that it cannot be
// replicated while attached, and a file detached gives its reference back.
//
// A replicated file is detached again, and the statement fails: writes to
// it from c would take neither its write lock nor the replicator's
// committed call, and would checkpoint it, so the replica would miss them.
// That covers a connection of the file itself, which writes to the file
// under the attached name through a pager of its own.
func (c *conn) syncAttached() error {
	// A broken connection runs nothing more, and keeps its references
	// until it closes.
	if c.c.Broken() || len(c.attached) == 0 && !c.c.Attached() {
		return nil
	}
	schemas, names := c.c.Attachments()
	kept := make([]attachment, 0, len(schemas))
	stays := make([]bool, len(c.attached))
	var add []int // indexes in schemas
	for i := range schemas {
		if j := slices.IndexFunc(c.attached, func(a attachment) bool { return a.schema == schemas[i] && a.name == names[i] }); j >= 0 {
			stays[j] = true
			kept = append(kept, c.attached[j])
		} else {
			add = append(add, i)
		}
	}
	var drop []attachment
	for j, a := range c.attached {
		if !stays[j] {
			drop = append(drop, a)
		}
	}
	var errs []error
	var detach []string
	for _, i := range add {
		// ATTACH opened the file a moment ago.
		file, err := fileOf(names[i])
		if err == nil {
			writeLocks.Lock()
			l := findWriteLock(file)
			switch {
			case l != nil && l.attached:
				err = fmt.Errorf("sqlite: %s is replicated: only a connection that opens it can write to it, ATTACH cannot", names[i])
			case l == nil:
				l = newWriteLock(file, names[i])
				fallthrough
			default:
				l.refs++
				l.attachRefs++
				kept = append(kept, attachment{schemas[i], names[i], l})
			}
			writeLocks.Unlock()
		}
		if err != nil {
			errs = append(errs, err)
			detach = append(detach, schemas[i])
		}
	}
	for _, a := range drop {
		dropAttachment(a.l)
	}
	c.attached = kept
	for _, schema := range detach {
		if err := c.c.Exec(`DETACH "` + strings.ReplaceAll(schema, `"`, `""`) + `"`); err != nil {
			// Right after ATTACH, which only read the schema of the file,
			// only a failure of SQLite itself (memory, I/O) stops DETACH,
			// and that retires c.
			c.bad = true
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// dropAttachment gives back the reference of an attachment to l.
func dropAttachment(l *writeLock) {
	writeLocks.Lock()
	l.attachRefs--
	writeLocks.Unlock()
	closeWriteLock(l, nil)
}

// lockFile is replhook.Lock.
func lockFile(ctx context.Context, path string) (unlock func(), err error) {
	l, err := attachedLock(path)
	if err != nil {
		return nil, err
	}
	if err := l.acquire(ctx, math.MaxInt64); err != nil {
		return nil, err
	}
	return func() { l.release(nil) }, nil
}

// tryLockFile is replhook.TryLock.
func tryLockFile(path string) (unlock func(), ok bool, err error) {
	l, err := attachedLock(path)
	if err != nil {
		return nil, false, err
	}
	// With no wait, acquire fails only when the lock is held.
	if l.acquire(context.Background(), 0) != nil {
		return nil, false, nil
	}
	return func() { l.release(nil) }, true, nil
}

// attachedLock is the write lock of path, which must be attached.
func attachedLock(path string) (*writeLock, error) {
	file, err := fileOf(path)
	if err != nil {
		return nil, err
	}
	writeLocks.Lock()
	l := findWriteLock(file)
	writeLocks.Unlock()
	if l == nil || !l.attached {
		return nil, errors.New("sqlite: " + path + " is not replicated")
	}
	return l, nil
}

// written holds the files a statement of the program wrote to while they
// were not replicated (writeLock.wrote), for as long as the process runs:
// the write lock of a file goes with its last connection, and the mark must
// not, or a program that wrote through a sql.DB it closed could start
// replication after it. An entry goes once its path no longer names its
// file (deleted, moved, replaced): a new file may then have its identity
// (the inode on unix), and was never written. Its lock is taken last, after
// any other.
var written struct {
	sync.Mutex
	files []writtenFile
}

// A writtenFile is a file written and the name it was opened by.
type writtenFile struct {
	path string
	file os.FileInfo
}

// markWritten notes that file, opened by path, was written while not
// replicated.
func markWritten(path string, file os.FileInfo) {
	if wasWritten(file) {
		return
	}
	written.Lock()
	defer written.Unlock()
	written.files = append(written.files, writtenFile{path, file})
}

// wasWritten says markWritten noted file, and drops the entries whose path
// no longer names their file.
func wasWritten(file os.FileInfo) bool {
	written.Lock()
	defer written.Unlock()
	found := false
	written.files = slices.DeleteFunc(written.files, func(w writtenFile) bool {
		now, err := os.Stat(w.path)
		if err != nil || !os.SameFile(now, w.file) {
			return true
		}
		found = found || os.SameFile(w.file, file)
		return false
	})
	return found
}
