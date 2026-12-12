// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replica

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/superfly/ltx"

	"github.com/liustack/sqlite/internal/csqlite"
	"github.com/liustack/sqlite/internal/replhook"
	"github.com/liustack/sqlite/internal/vfs"
	"github.com/liustack/sqlite/replica/internal/capture"
)

// RemoveLocal removes the database name from this machine, with its WAL,
// shared memory and staging folder, so that the next Start restores the
// latest state of the replica. Stop every process that has the database
// open first: RemoveLocal fails while one does, or while one replicates it,
// and keeps both out until it returns.
//
// It uploads the staged files not uploaded yet that go on from the end of
// the replica, restores the replica with every check RestoreFile makes, and
// removes the files only when the restored database is the local one, page
// for page. It never stages anything. When the replica does not hold the
// database as it is (it went apart, its last commits were never staged, the
// replica cannot be restored, or the store cannot be reached), it moves the
// files into a new folder beside the database instead, and returns its
// path: nothing is ever lost. Before it removes or moves anything, it
// writes the name of that folder in name.removing: from then on until it
// ends, no connection of the driver opens the database, in any process
// (sqlite.Open fails, naming RemoveLocal). A connection that opened it a
// moment before waits for its lock, and once the files are gone, a write
// it tries fails: nothing it writes commits. A removal or a move that stopped
// half way, such as when the process was killed, goes on into the same
// folder the next time RemoveLocal runs.
//
// opts may hold DriverOptions, for the check of the restore. At and AtTXID
// are refused: the latest state is the one compared.
func RemoveLocal(ctx context.Context, name string, store Store, opts ...RestoreOption) (movedTo string, err error) {
	if err := store.check(); err != nil {
		return "", err
	}
	o, err := restoreOpts(opts)
	if err != nil {
		return "", err
	}
	if o.n > 0 {
		return "", errors.New("replica: RemoveLocal compares the latest state: At and AtTXID are refused")
	}
	if name, err = resolvedName(name); err != nil {
		return "", err
	}
	dir, moving, err := readIntent(name)
	if err != nil {
		return "", err
	}
	if !moving && len(localFiles(name)) == 0 {
		return "", nil
	}
	// No process replicates the database or opens it until the end.
	lk, err := capture.TryLockStaging(name)
	if errors.Is(err, capture.ErrStagedElsewhere) {
		return "", fmt.Errorf("replica: a process replicates %s: stop it before RemoveLocal", name)
	} else if err != nil {
		return "", err
	}
	var db *csqlite.Conn
	if _, err := os.Lstat(name); err == nil {
		// The note of a move that stopped keeps every other open out.
		allow := replhook.AllowOpen(name)
		db, err = lockDB(name)
		allow()
		if err != nil {
			lk.Unlock()
			return "", err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		lk.Unlock()
		return "", err
	}
	if moving {
		return dir, moveAside(name, dir, db, lk)
	}
	same := false
	if db != nil {
		// When the replica cannot tell, the files are kept.
		same, _ = heldByReplica(ctx, name, store, db, o)
	}
	// From the note on, no connection of the driver opens the database, in
	// any process (replhook.OpenGuard): nothing writes to it between the
	// check and the removal, also once db is closed where an open file
	// cannot be removed, and files a removal or a move left half way are
	// never opened as a database of their own.
	dir = fmt.Sprintf("%s.removed-%s", name, time.Now().UTC().Format("20060102T150405.000000000Z"))
	if err := writeIntent(name, dir); err != nil {
		if db != nil {
			db.Close()
		}
		lk.Unlock()
		return "", err
	}
	if same {
		if removeChecked != nil {
			removeChecked()
		}
		return "", removeFiles(name, dir, db, lk)
	}
	// Staged files with no database, or a database the replica does not
	// hold: kept.
	return dir, moveAside(name, dir, db, lk)
}

// resolvedName is the name SQLite gives the file it opens at name (its
// xFullPathname): the files RemoveLocal removes are those SQLite uses, and
// the name it lets itself open with (replhook.AllowOpen) is the one the
// open of the database is checked with (replhook.OpenGuard). On unix that
// follows each symbolic link as it comes, so that ".." after a link is
// taken from the folder the link points to. Windows follows none.
func resolvedName(name string) (string, error) {
	p, rc := vfs.FullPathname(name)
	if rc != vfs.OK && rc != vfs.OKSymlink {
		return "", fmt.Errorf("replica: %s: SQLite cannot name the file (result code %d)", name, rc)
	}
	return p, nil
}

// localFiles are the files of the database name that are there.
func localFiles(name string) []string {
	var there []string
	for _, f := range []string{name, name + "-wal", name + "-shm", name + "-journal", name + "-replica"} {
		if _, err := os.Lstat(f); err == nil {
			there = append(there, f)
		}
	}
	return there
}

// lockDB opens the database name and holds its exclusive lock until the
// connection closes, so that no connection of any process reads or writes
// it meanwhile. It fails while a connection has the database open: in WAL
// mode an idle connection holds a shared lock.
func lockDB(name string) (*csqlite.Conn, error) {
	c, err := csqlite.Open(name, csqlite.OpenReadWrite|csqlite.OpenNoMutex, "")
	if err != nil {
		return nil, err
	}
	if err := c.Exec("PRAGMA locking_mode=EXCLUSIVE; BEGIN EXCLUSIVE; COMMIT"); err != nil {
		c.Close()
		return nil, fmt.Errorf("replica: %s is open in a process: stop every process that has it open before RemoveLocal (%w)", name, err)
	}
	return c, nil
}

// heldByReplica uploads the staged files of the database name that go on
// from the end of the replica, restores the replica, and reports whether it
// is the database db has open, page for page.
func heldByReplica(ctx context.Context, name string, store Store, db *csqlite.Conn, opt restoreOptions) (bool, error) {
	client, path, err := store.client()
	if err != nil {
		return false, err
	}
	r := &replicator{store: store, client: client, path: path, name: name, sched: defaultSchedule(24 * time.Hour)}
	if err := probe(ctx, client, path); err != nil {
		return false, err
	}
	files, err := listRemote(ctx, client, path)
	if err != nil {
		return false, err
	}
	end, err := readEnd(ctx, client, files)
	if err != nil {
		return false, err
	}
	staged, err := capture.Staged(name)
	if err != nil {
		return false, err
	}
	for _, f := range staged {
		if f.TXID <= end.txid {
			continue
		}
		// Each goes on from the replica as it ends.
		if f.Min != end.txid+1 || end.txid > 0 && f.Pre != end.post || end.txid == 0 && f.Min != 1 {
			return false, nil
		}
		if err := r.putFile(ctx, 0, filepath.Join(capture.StageDir(name), ltx.FormatFilename(f.Min, f.TXID))); err != nil {
			return false, err
		}
		end = remoteEnd{txid: f.TXID, post: f.Post}
	}
	if end.txid == 0 {
		return false, nil
	}
	b, err := restoreBeside(ctx, client, path, name, opt)
	if err != nil {
		return false, err
	}
	defer b.remove()
	if b.txid != end.txid {
		return false, nil
	}
	return samePages(db, b.tmp, b.pageSize)
}

// samePages says the database db has open holds the pages of the file
// restored, of size bytes each, and no more.
func samePages(db *csqlite.Conn, restored string, size int) (bool, error) {
	f, err := os.Open(restored)
	if err != nil {
		return false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return false, err
	}
	if err := beginRead(db); err != nil {
		return false, err
	}
	defer db.Exec("ROLLBACK")
	n, err := db.PageCount()
	if err != nil {
		return false, err
	}
	if int64(n)*int64(size) != st.Size() {
		return false, nil
	}
	lock := ltx.LockPgno(uint32(size))
	mine, theirs := make([]byte, size), make([]byte, size)
	for p := uint32(1); p <= n; p++ {
		if p == lock {
			continue
		}
		if err := db.ReadPage(p, mine); err != nil {
			// Another page size: not the same database.
			return false, nil
		}
		if _, err := f.ReadAt(theirs, int64(p-1)*int64(size)); err != nil {
			return false, err
		}
		if !bytes.Equal(mine, theirs) {
			return false, nil
		}
	}
	return true, nil
}

// beginRead opens a read transaction on conn.
func beginRead(conn *csqlite.Conn) error {
	if err := conn.Exec("BEGIN"); err != nil {
		return err
	}
	if err := conn.Exec("SELECT 1 FROM sqlite_schema LIMIT 1"); err != nil {
		conn.Exec("ROLLBACK")
		return err
	}
	return nil
}

// removeFiles removes the files of the database name, which db holds
// locked, and lk, the lock of its staging, let go at the end, then dir,
// the empty folder writeIntent made, and the note. Its WAL goes into the
// database first, so that the database file alone is the database: a
// removal that stops half way leaves no commit in a WAL alone, and the
// next RemoveLocal moves what is left into dir.
func removeFiles(name, dir string, db *csqlite.Conn, lk *capture.StagingLock) error {
	unlocked := false
	defer func() {
		if !unlocked {
			lk.Unlock()
		}
	}()
	if _, _, err := db.Checkpoint(csqlite.CheckpointTruncate); err != nil {
		db.Close()
		return err
	}
	if runtime.GOOS == "windows" {
		// An open file cannot be removed there.
		db.Close()
	}
	for _, f := range []string{name, name + "-wal", name + "-shm", name + "-journal"} {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			db.Close()
			return err
		}
	}
	db.Close()
	// The lock of the staging is in it: on unix it goes on as the folder
	// goes. Windows removes no folder with a file open in it.
	if runtime.GOOS == "windows" {
		lk.Unlock()
		unlocked = true
	}
	if err := os.RemoveAll(name + "-replica"); err != nil {
		return err
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := capture.SyncDir(filepath.Dir(name)); err != nil {
		return err
	}
	return os.Remove(intentName(name))
}

// Set by tests: removeChecked runs once RemoveLocal found the replica
// holds the database, before it removes it, and movingHook as it moved
// each file aside, which its error fails.
var (
	removeChecked func()
	movingHook    func(string) error
)

// intentName is the file that holds the folder a move aside of the
// database name goes into, until the move ended.
func intentName(name string) string { return replhook.RemovingFile(name) }

// readIntent reads the folder of a move aside of the database name that
// did not end, if any.
func readIntent(name string) (dir string, ok bool, err error) {
	b, err := os.ReadFile(intentName(name))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	} else if err != nil {
		return "", false, err
	}
	base := strings.TrimSpace(string(b))
	if base == "" || strings.ContainsAny(base, `/\`) {
		return "", false, fmt.Errorf("replica: %s is damaged: it names no folder beside %s", intentName(name), name)
	}
	return filepath.Join(filepath.Dir(name), base), true, nil
}

// writeIntent writes the folder dir, beside the database name, as the one
// its move aside goes into, durably, and makes the folder.
func writeIntent(name, dir string) error {
	tmp := intentName(name) + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(filepath.Base(dir) + "\n")
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, intentName(name))
	}
	if err == nil {
		err = os.Mkdir(dir, 0o755)
	}
	if err == nil {
		err = capture.SyncDir(filepath.Dir(name))
	}
	return err
}

// moveAside moves the files of the database name into dir, which
// writeIntent named, and removes the intent once all are there. db, when
// not nil, holds the database locked, and lk the lock of its staging: both
// go. When a move fails, the next RemoveLocal goes on from there.
func moveAside(name, dir string, db *csqlite.Conn, lk *capture.StagingLock) error {
	unlocked := false
	defer func() {
		if !unlocked {
			lk.Unlock()
		}
	}()
	// A RemoveLocal stopped between its note and the folder left no folder:
	// a rename into it would fail as if the file were gone.
	if err := os.MkdirAll(dir, 0o755); err != nil {
		if db != nil {
			db.Close()
		}
		return err
	}
	if db != nil {
		// Every commit goes into the database file before anything moves:
		// a move that stops half way leaves no commit in a WAL alone, apart
		// from its database.
		if _, _, err := db.Checkpoint(csqlite.CheckpointTruncate); err != nil {
			db.Close()
			return err
		}
	}
	if db != nil && runtime.GOOS == "windows" {
		// An open file cannot be moved there.
		db.Close()
		db = nil
	}
	for _, f := range []string{name, name + "-wal", name + "-shm", name + "-journal", name + "-replica"} {
		if f == name+"-replica" {
			if db != nil {
				db.Close()
				db = nil
			}
			if runtime.GOOS == "windows" {
				// Windows moves no folder with a file open in it.
				lk.Unlock()
				unlocked = true
			}
		}
		if err := moveFile(f, filepath.Join(dir, filepath.Base(f))); err != nil {
			if db != nil {
				db.Close()
			}
			return fmt.Errorf("replica: moving %s aside into %s: %w (RemoveLocal again goes on)", f, dir, err)
		}
	}
	if db != nil {
		db.Close()
	}
	if err := capture.SyncDir(filepath.Dir(name)); err != nil {
		return err
	}
	return os.Remove(intentName(name))
}

// moveFile moves the file or folder from to to, which it never writes
// over, and does nothing when there is no from: a move that stopped moved
// it already, or there never was one. A staging folder already moved leaves
// at from only what this RemoveLocal made there, its locks: those go.
func moveFile(from, to string) error {
	if movingHook != nil {
		if err := movingHook(from); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(from); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if _, err := os.Lstat(to); err == nil {
		if strings.HasSuffix(from, "-replica") && onlyLocks(from) {
			return os.RemoveAll(from)
		}
		return fmt.Errorf("%s is there already", to)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Rename(from, to)
}

// onlyLocks says the staging folder dir holds the lock files and nothing
// else.
func onlyLocks(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if n := e.Name(); n != "lock" && n != "start" {
			return false
		}
	}
	return true
}
