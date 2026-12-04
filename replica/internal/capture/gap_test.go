// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package capture

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// writeInGap makes another writer commit once, right after the capturer
// synced its folder before a checkpoint: after the capturer read the WAL to
// its end and before the checkpoint. The write lock of the driver keeps out
// the writers of this process only.
func writeInGap(t *testing.T, c *Capturer, name, q string) *atomic.Bool {
	var done atomic.Bool
	SetTrace(func(e Change) {
		if e.Kind == ChangeDirSync && e.Path == c.Dir() && done.CompareAndSwap(false, true) {
			runOutside(t, name, q)
		}
	})
	t.Cleanup(func() { SetTrace(nil) })
	return &done
}

// A commit of another writer between the last read of the WAL and the
// checkpoint of Close is not checkpointed unstaged: the next capturer
// stages it with no full copy.
func TestCloseCheckpointGap(t *testing.T) {
	name := filepath.Join(t.TempDir(), "x.db")
	runOutside(t, name, "CREATE TABLE t(x)")
	c := open(t, name, testOptions(t))
	runOutside(t, name, "INSERT INTO t VALUES (1)")
	step(t, c)
	done := writeInGap(t, c, name, "INSERT INTO t VALUES (2)")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	SetTrace(nil)
	if !done.Load() {
		t.Fatal("no write in the gap")
	}
	if st, err := os.Stat(name + "-wal"); err == nil {
		t.Logf("WAL %d bytes", st.Size())
	}
	c2 := open(t, name, testOptions(t))
	if n := c2.FullCopies(); n != 0 {
		t.Fatalf("%d full copies: the write in the gap was checkpointed unstaged", n)
	}
	sameAs(t, c2, name)
}

// The same for the checkpoint a writer of the driver runs as it commits.
func TestCommitCheckpointGap(t *testing.T) {
	name := filepath.Join(t.TempDir(), "x.db")
	opt := testOptions(t)
	opt.CheckpointFrames = 4
	c := open(t, name, opt)
	db := openApp(t, name)
	run(t, db, "CREATE TABLE t(x)")
	step(t, c)
	done := writeInGap(t, c, name, "INSERT INTO t VALUES (randomblob(3000))")
	for i := 0; !done.Load(); i++ {
		if i == 100 {
			t.Fatal("no checkpoint at a commit")
		}
		run(t, db, "INSERT INTO t VALUES (randomblob(3000))")
	}
	SetTrace(nil)
	for range 20 {
		run(t, db, "INSERT INTO t VALUES (randomblob(3000))")
	}
	step(t, c)
	if n := c.FullCopies(); n != 0 {
		t.Fatalf("%d full copies: the write in the gap was checkpointed unstaged", n)
	}
	sameAs(t, c, name)
}
