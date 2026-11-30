// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package csqlite

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The tests of this file break a connection while SQLite holds locks for it,
// as a panic in a host callback that SQLite went on after does, and close
// it. The other connections of the file then go on as if the process of the
// broken one had died.

// brokenPair opens a and b on one file, a first, in the journal mode given.
func brokenPair(t *testing.T, mode string) (a, b *Conn, path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "b.db")
	a, err := openRaw(t, path, OpenReadWrite|OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Exec("PRAGMA journal_mode=" + mode + "; CREATE TABLE t(x)"); err != nil {
		t.Fatal(err)
	}
	b, err = openRaw(t, path, OpenReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	if err := b.BusyTimeout(200); err != nil {
		t.Fatal(err)
	}
	return a, b, path
}

// breakAndClose breaks c and closes it.
func breakAndClose(t *testing.T, c *Conn) {
	t.Helper()
	poison(c.sp, "test: a host callback panicked")
	if err := c.Close(); !strings.Contains(errString(err), ErrBroken.Error()) {
		t.Fatalf("Close of a broken connection: %v", err)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// count is the number of rows of t that c sees.
func count(t *testing.T, c *Conn) int {
	t.Helper()
	s, _, err := c.Prepare("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Finalize()
	if row, err := s.Step(); err != nil || !row {
		t.Fatalf("count: %v, %v", row, err)
	}
	return int(s.ColumnInt64(0))
}

// A connection broken in a write transaction of a WAL database: another
// connection writes, and does not see what the broken one did not commit.
func TestBrokenConnLetsGoOfTheWALWriteLock(t *testing.T) {
	a, b, _ := brokenPair(t, "WAL")
	if err := a.Exec("BEGIN IMMEDIATE; INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	breakAndClose(t, a)
	if err := b.Exec("INSERT INTO t VALUES (2)"); err != nil {
		t.Fatalf("a write after the broken connection closed: %v", err)
	}
	if n := count(t, b); n != 1 {
		t.Errorf("%d rows, want 1: the broken connection's row was not committed", n)
	}
}

// A connection broken in a read transaction of a WAL database: the WAL can
// start over, which the read it held would keep it from.
func TestBrokenConnLetsGoOfItsReadMark(t *testing.T) {
	a, b, path := brokenPair(t, "WAL")
	if err := b.Exec("INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if err := a.Exec("BEGIN; SELECT count(*) FROM t"); err != nil {
		t.Fatal(err)
	}
	if err := b.Exec("INSERT INTO t VALUES (2)"); err != nil {
		t.Fatal(err)
	}
	breakAndClose(t, a)
	if _, _, err := b.Checkpoint(CheckpointTruncate); err != nil {
		t.Fatalf("a TRUNCATE checkpoint after the broken reader closed: %v", err)
	}
	if fi, err := os.Stat(path + "-wal"); err != nil || fi.Size() != 0 {
		t.Errorf("the WAL after a TRUNCATE checkpoint: %v, %v", fi, err)
	}
}

// A connection broken in a write transaction of a rollback journal, after it
// wrote pages to the database file: the next connection rolls them back from
// the journal, as after a crash, and writes.
func TestBrokenConnLeavesAHotJournal(t *testing.T) {
	a, b, path := brokenPair(t, "DELETE")
	if err := b.Exec("INSERT INTO t VALUES (zeroblob(100))"); err != nil {
		t.Fatal(err)
	}
	// A cache of a few pages, so that the transaction spills to the file.
	if err := a.Exec("PRAGMA cache_size=2; BEGIN; WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM s WHERE i < 500) INSERT INTO t SELECT zeroblob(1000) FROM s"); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if before.Size() < 500*1000 {
		t.Fatalf("the database file is %d bytes: the transaction did not spill to it", before.Size())
	}
	breakAndClose(t, a)
	if _, err := os.Stat(path + "-journal"); err != nil {
		t.Fatalf("no journal after the broken connection closed: %v", err)
	}
	if n := count(t, b); n != 1 {
		t.Errorf("%d rows, want 1: the broken connection's rows were not committed", n)
	}
	if _, err := os.Stat(path + "-journal"); !os.IsNotExist(err) {
		t.Errorf("the journal is still there after a read rolled it back: %v", err)
	}
	if err := b.Exec("INSERT INTO t VALUES (2)"); err != nil {
		t.Fatalf("a write after the broken connection closed: %v", err)
	}
	if err := b.Exec("PRAGMA integrity_check"); err != nil {
		t.Fatal(err)
	}
}

// Closing a broken connection closes every file SQLite opened for it.
func TestBrokenConnClosesItsFiles(t *testing.T) {
	before := liveFiles()
	path := filepath.Join(t.TempDir(), "f.db")
	a, err := openRaw(t, path, OpenReadWrite|OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Exec("PRAGMA journal_mode=WAL; CREATE TABLE t(x); BEGIN; INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if len(liveFiles()) == len(before) {
		t.Fatal("no file open")
	}
	breakAndClose(t, a)
	if after := liveFiles(); !maps.Equal(after, before) {
		t.Errorf("%d files open after the broken connection closed, %d before", len(after), len(before))
	}
}

// A connection that closes as it should leaves no file of it behind.
func TestCloseForgetsItsFiles(t *testing.T) {
	a, err := openRaw(t, filepath.Join(t.TempDir(), "g.db"), OpenReadWrite|OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Exec("PRAGMA journal_mode=WAL; CREATE TABLE t(x); INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	st := a.st
	if len(st.open) == 0 {
		t.Fatal("the stack knows of no open file")
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if len(st.open) != 0 {
		t.Errorf("%d files left on the stack after Close", len(st.open))
	}
}
