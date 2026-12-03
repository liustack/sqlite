// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replica

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/superfly/ltx"

	"github.com/liustack/sqlite"
	"github.com/liustack/sqlite/internal/csqlite"
	"github.com/liustack/sqlite/replica/internal/capture"
)

// RemoveLocal removes the database name from this machine, with its WAL,
// shared memory and staging folder, so that the next Start restores the
// latest state of the replica. Stop every process that has the database
// open first: RemoveLocal fails while one does, or while one replicates it.
//
// It uploads what is staged and not uploaded yet, then removes the files
// only when the replica holds every write of the database. When it cannot
// tell (the database went apart from the replica, or the store cannot be
// reached), it moves the files into a new folder beside the database
// instead, and returns its path: nothing is ever lost.
func RemoveLocal(ctx context.Context, name string, store Store) (movedTo string, err error) {
	if _, _, err := store.client(); err != nil {
		return "", err
	}
	files := localFiles(name)
	if len(files) == 0 {
		return "", nil
	}
	if err := notOpen(name); err != nil {
		return "", err
	}
	if _, err := os.Stat(name); err != nil {
		// Staged files with no database: they may hold writes the replica
		// does not, so they are kept.
		return moveAside(name, files)
	}
	if held, err := heldByReplica(ctx, name, store); err != nil || !held {
		return moveAside(name, files)
	}
	for _, f := range files {
		if err := os.RemoveAll(f); err != nil {
			return "", err
		}
	}
	return "", nil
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

// notOpen checks that no connection has the database name open, in any
// process, and that no process replicates it: an exclusive lock of the
// database fails while a connection has it open.
func notOpen(name string) error {
	if _, err := os.Stat(name); err == nil {
		c, err := csqlite.Open(name, csqlite.OpenReadWrite|csqlite.OpenNoMutex, "")
		if err != nil {
			return err
		}
		err = c.Exec("PRAGMA locking_mode=EXCLUSIVE; BEGIN EXCLUSIVE; COMMIT")
		c.Close()
		if err != nil {
			return fmt.Errorf("replica: %s is open in a process: stop every process that has it open before RemoveLocal (%w)", name, err)
		}
	}
	if capture.Replicated(name) {
		return fmt.Errorf("replica: a process replicates %s: stop it before RemoveLocal", name)
	}
	return nil
}

// heldByReplica uploads what the database name has not uploaded, and
// reports whether the replica then holds the database as it is.
func heldByReplica(ctx context.Context, name string, store Store) (bool, error) {
	db, err := sqlite.Open(name)
	if err != nil {
		return false, err
	}
	if err := Start(ctx, db, store); err != nil {
		db.Close()
		return false, err
	}
	if err := db.Close(); err != nil {
		return false, err
	}
	client, path, err := store.client()
	if err != nil {
		return false, err
	}
	remote, err := listRemote(ctx, client, path)
	if err != nil {
		return false, err
	}
	end, err := readEnd(ctx, client, remote)
	if err != nil || end.txid == 0 {
		return false, err
	}
	sum, err := fileChecksum(name)
	return err == nil && sum == end.post, err
}

// fileChecksum is the LTX checksum of the database file name, closed and
// checkpointed.
func fileChecksum(name string) (ltx.Checksum, error) {
	f, err := os.Open(name)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var hdr [100]byte
	if _, err := f.ReadAt(hdr[:], 0); err != nil {
		return 0, err
	}
	size := int(hdr[16])<<8 | int(hdr[17])
	if size == 1 {
		size = 65536
	}
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	lock := ltx.LockPgno(uint32(size))
	page := make([]byte, size)
	var sum ltx.Checksum
	for p := uint32(1); int64(p)*int64(size) <= st.Size(); p++ {
		if p == lock {
			continue
		}
		if _, err := f.ReadAt(page, int64(p-1)*int64(size)); err != nil {
			return 0, err
		}
		sum ^= ltx.ChecksumPage(p, page)
	}
	return sum | ltx.ChecksumFlag, nil
}

// moveAside moves files into a new folder beside the database name, and
// returns it.
func moveAside(name string, _ []string) (string, error) {
	dir := fmt.Sprintf("%s.removed-%s", name, time.Now().UTC().Format("20060102T150405.000000000Z"))
	if err := os.Mkdir(dir, 0o755); err != nil {
		return "", err
	}
	for _, f := range localFiles(name) {
		if err := os.Rename(f, filepath.Join(dir, filepath.Base(f))); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return dir, err
		}
	}
	return dir, nil
}
