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
