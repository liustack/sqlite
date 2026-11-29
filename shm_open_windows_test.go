// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build windows && (amd64 || arm64)

package sqlite_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// shmLeftBehind makes a database in WAL mode that no connection has open,
// with a -shm beside it, as a process that was killed leaves one, and
// returns the name of the database for a DSN and the path of the -shm.
func shmLeftBehind(t *testing.T) (dsn, shm string) {
	t.Helper()
	path := filePath(t, "a.db")
	shm = filepath.FromSlash(path) + "-shm"
	dsn = path + "?_pragma=journal_mode(WAL)"
	db := openDB(t, dsn)
	if _, err := db.Exec("CREATE TABLE t(x)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shm, make([]byte, 32768), 0o644); err != nil {
		t.Fatal(err)
	}
	return dsn, shm
}

// holdFile opens name as another program would, such as a virus scanner,
// for access, letting the others do what share says, and lets go of it
// after 150 ms.
func holdFile(t *testing.T, name string, access, share uint32) windows.Handle {
	t.Helper()
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, access, share, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatalf("holding %s: %v", name, err)
	}
	time.AfterFunc(150*time.Millisecond, func() { windows.CloseHandle(h) })
	return h
}

// writes opens the database and writes to it.
func writes(t *testing.T, dsn string) error {
	t.Helper()
	db := openDB(t, dsn)
	_, err := db.Exec("INSERT INTO t VALUES (1)")
	return err
}

// Another program has the -shm open for a moment and lets nobody else open
// it. The open of the database waits for it, as it does for the database
// file.
func TestOpenWhileTheShmIsHeld(t *testing.T) {
	dsn, shm := shmLeftBehind(t)
	holdFile(t, shm, windows.GENERIC_READ, 0)
	if err := writes(t, dsn); err != nil {
		t.Fatalf("while another program holds the -shm: %v", err)
	}
}

// Another program has the -shm open for a moment and lets the others read
// it, not write it. The open waits for it: a -shm opened for reading only
// would let no connection of the process write the database.
func TestOpenWhileTheShmIsHeldForReading(t *testing.T) {
	dsn, shm := shmLeftBehind(t)
	holdFile(t, shm, windows.GENERIC_READ, windows.FILE_SHARE_READ)
	if err := writes(t, dsn); err != nil {
		t.Fatalf("while another program reads the -shm: %v", err)
	}
}

// The -shm was deleted while another program had it open: Windows keeps
// the file until that program lets go of it, and lets nobody open it until
// then. A program that closes its database and opens it again meets this,
// as the last connection deletes the -shm. The open waits for the file to
// go.
func TestOpenWhileTheShmIsBeingDeleted(t *testing.T) {
	dsn, shm := shmLeftBehind(t)
	h := holdFile(t, shm, windows.DELETE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE)
	// As DeleteFile did before Windows 10, and still does on some file
	// systems: the name stays until the last handle is closed.
	del := byte(1)
	if err := windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &del, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(shm); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the -shm being deleted: stat says %v, want an error that is not \"does not exist\"", err)
	}
	if err := writes(t, dsn); err != nil {
		t.Fatalf("while the -shm is being deleted: %v", err)
	}
}
