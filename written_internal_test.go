// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/liustack/sqlite/internal/replhook"
)

// The files written are kept in a table of at most writtenMax entries,
// the oldest dropped first.
func TestWroteRecordBounded(t *testing.T) {
	dir := t.TempDir()
	for i := range writtenMax + 50 {
		db, err := Open(filepath.Join(dir, fmt.Sprintf("%d.db", i)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("CREATE TABLE t(x)"); err != nil {
			t.Fatal(err)
		}
		db.Close()
	}
	written.Lock()
	n := len(written.files)
	written.Unlock()
	if n > writtenMax {
		t.Fatalf("%d files kept, at most %d", n, writtenMax)
	}
}

// A file written, closed, deleted and made again at its path, which may
// take its inode, is another file: it was never written.
func TestWroteRecordInodeReuse(t *testing.T) {
	name := filepath.Join(t.TempDir(), "x.db")
	for round := range 20 {
		db, err := Open(name)
		if err != nil {
			t.Fatal(err)
		}
		if round%2 == 0 {
			if _, err := db.Exec("CREATE TABLE t(x)"); err != nil {
				t.Fatal(err)
			}
			db.Close()
			for _, s := range []string{"", "-wal", "-shm"} {
				os.Remove(name + s)
			}
			continue
		}
		if err := db.Ping(); err != nil {
			t.Fatal(err)
		}
		path := name
		if p, err := filepath.EvalSymlinks(name); err == nil {
			path = p
		}
		detach, err := replhook.AttachOpen(context.Background(), path, nil, nil)
		if errors.Is(err, replhook.ErrWritten) {
			t.Fatalf("round %d: a new file at the path of one written is taken as written", round)
		} else if err != nil {
			t.Fatal(err)
		}
		detach()
		db.Close()
		for _, s := range []string{"", "-wal", "-shm"} {
			os.Remove(name + s)
		}
	}
}

// A write that commits and lets go of the file's last connection while
// AttachOpen and Follow look up the files written still fails them: the
// lookup comes once the attach holds the file's write lock, which then
// stays.
func TestWroteRecordWhileAttaching(t *testing.T) {
	for _, follow := range []bool{false, true} {
		name := filepath.Join(t.TempDir(), "x.db")
		db, err := Open(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Ping(); err != nil {
			t.Fatal(err)
		}
		db.Close()
		path := name
		if p, err := filepath.EvalSymlinks(name); err == nil {
			path = p
		}
		writtenLookedUp = func() {
			writtenLookedUp = nil
			db, err := Open(name)
			if err != nil {
				t.Error(err)
				return
			}
			defer db.Close()
			if _, err := db.Exec("CREATE TABLE t(x)"); err != nil {
				t.Error(err)
			}
		}
		var end func()
		if follow {
			end, err = replhook.Follow(context.Background(), path)
		} else {
			end, err = replhook.AttachOpen(context.Background(), path, nil, nil)
		}
		writtenLookedUp = nil
		if err == nil {
			end()
			t.Fatalf("follow %v: a write as the attach looked up the files written went unseen", follow)
		} else if !errors.Is(err, replhook.ErrWritten) {
			t.Fatal(err)
		}
	}
}
