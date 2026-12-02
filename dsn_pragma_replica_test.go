// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite_test

import (
	"path/filepath"
	"testing"

	"github.com/liustack/sqlite/internal/replhook"
)

// A PRAGMA of the DSN that writes the file gives the write lock back as a
// write does: the replicator is told of the commit, with the frames of the
// WAL it left.
func TestAttachCommittedDSNPragma(t *testing.T) {
	name := filepath.Join(t.TempDir(), "x.db")
	var calls []uint32
	detach, err := replhook.Attach(realName(t, name), func(frames, salt uint32, limit int64) {
		calls = append(calls, frames)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer detach()
	db := openDB(t, name)
	if _, err := db.Exec("CREATE TABLE t(x)"); err != nil {
		t.Fatal(err)
	}
	before := len(calls)
	db2 := openDB(t, "file:"+name+"?_pragma=user_version(3)")
	if err := db2.Ping(); err != nil {
		t.Fatal(err)
	}
	if len(calls) != before+1 || calls[len(calls)-1] == 0 {
		t.Fatalf("committed was called %v: want one more call, with frames, for the PRAGMA", calls)
	}
	// A PRAGMA that only sets a flag writes nothing to tell of.
	before = len(calls)
	db3 := openDB(t, "file:"+name+"?_pragma=foreign_keys(1)")
	if err := db3.Ping(); err != nil {
		t.Fatal(err)
	}
	if len(calls) != before {
		t.Fatalf("committed was called %v for a PRAGMA that does not write", calls[before:])
	}
}
