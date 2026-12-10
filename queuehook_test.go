// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/liustack/sqlite/internal/queuehook"
)

// signalOf is the write signal of the file db has open.
func signalOf(t *testing.T, db *sql.DB) *queuehook.Signal {
	t.Helper()
	c, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var s *queuehook.Signal
	if err := c.Raw(func(dc any) (err error) {
		s, err = queuehook.Of(dc)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

// fired says whether ch is closed within d.
func fired(ch <-chan struct{}, d time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(d):
		return false
	}
}

// The signal of a file fires when a write that carried queuehook.Wake ends:
// an autocommit statement, a transaction that commits, and a statement group
// commit ran on another connection. Whoever saw it fire sees the rows. A
// write with no Wake does not fire it.
func TestQueueSignalWrites(t *testing.T) {
	db := mOpen(t, mPath(t)+asSQLite)
	mExec(t, db, `CREATE TABLE t (x)`)
	s := signalOf(t, db)
	wake := queuehook.Wake{}

	n, ch := s.Wait()
	mExec(t, db, `INSERT INTO t VALUES (?)`, 0)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	mExec(t, tx, `INSERT INTO t VALUES (?)`, 0)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if fired(ch, 50*time.Millisecond) {
		t.Fatal("writes with no Wake fired the signal")
	}

	mExec(t, db, `INSERT INTO t VALUES (?)`, 1, wake)
	if !fired(ch, time.Second) {
		t.Fatal("no signal after an autocommit write with Wake")
	}
	if n2, _ := s.Wait(); n2 == n {
		t.Fatal("the count did not change")
	}

	if tx, err = db.Begin(); err != nil {
		t.Fatal(err)
	}
	mExec(t, tx, `INSERT INTO t VALUES (?)`, 2, wake)
	mExec(t, tx, `INSERT INTO t VALUES (?)`, 0)
	_, ch = s.Wait()
	if fired(ch, 50*time.Millisecond) {
		t.Fatal("signal before the transaction committed")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if !fired(ch, time.Second) {
		t.Fatal("no signal after the commit of a transaction with a Wake")
	}
	if got := mCount(t, db, `SELECT count(*) FROM t WHERE x = 2`); got != 1 {
		t.Fatal("the row is not there after the signal")
	}
	// The connection is like any other after: its next write does not fire.
	_, ch = s.Wait()
	for range 4 {
		mExec(t, db, `INSERT INTO t VALUES (?)`, 0)
	}
	if fired(ch, 50*time.Millisecond) {
		t.Fatal("a write after one with Wake fired the signal")
	}

	// Statements that queue behind a transaction are merged into a batch,
	// run by another connection: once the signal has fired and is quiet,
	// all of them are there.
	holder, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	mExec(t, holder, `INSERT INTO t VALUES (?)`, 0)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { mExec(t, db, `INSERT INTO t VALUES (?)`, 3, wake) })
	}
	time.Sleep(50 * time.Millisecond)
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	for {
		n, ch := s.Wait()
		if mCount(t, db, `SELECT count(*) FROM t WHERE x = 3`) == 8 {
			break
		}
		if !fired(ch, time.Second) {
			t.Fatalf("no signal after count %d, and the merged rows are not all there", n)
		}
	}
	wg.Wait()
}

// The signal of a file is the same one after the pool closed every
// connection and opened new ones.
func TestQueueSignalOutlivesConnections(t *testing.T) {
	db := mOpen(t, mPath(t)+asSQLite)
	mExec(t, db, `CREATE TABLE t (x)`)
	s := signalOf(t, db)
	db.SetMaxIdleConns(0) // every connection closes as it is given back
	mExec(t, db, `INSERT INTO t VALUES (1)`)
	db.SetMaxIdleConns(2)
	_, ch := s.Wait()
	mExec(t, db, `INSERT INTO t VALUES (2)`, queuehook.Wake{})
	if !fired(ch, time.Second) {
		t.Fatal("no signal after the connections of the file were all closed and opened again")
	}
	if s2 := signalOf(t, db); s2 != s {
		t.Fatal("the file got another signal")
	}
}

// A database with no file has no signal.
func TestQueueSignalNoFile(t *testing.T) {
	db := mOpen(t, ":memory:")
	c, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	err = c.Raw(func(dc any) error {
		_, err := queuehook.Of(dc)
		return err
	})
	if err == nil {
		t.Fatal("a memory database gave a signal")
	}
	if _, err := queuehook.Of(42); err == nil {
		t.Fatal("something that is no connection of the driver gave a signal")
	}
}

// A statement that carried Wake and failed before it had the write lock
// leaves no mark on its connection: the next write of the connection, which
// has nothing to do with a queue, does not fire the signal.
func TestQueueSignalMarkDropped(t *testing.T) {
	db := mOpen(t, mPath(t)+asSQLite)
	db.SetMaxOpenConns(1)
	mExec(t, db, `CREATE TABLE t (x)`)
	s := signalOf(t, db)
	if _, err := db.Exec(`INSERT INTO nosuch VALUES (?)`, 1, queuehook.Wake{}); err == nil {
		t.Fatal("an insert into a table that is not there ran")
	}
	_, ch := s.Wait()
	mExec(t, db, `INSERT INTO t VALUES (?)`, 0)
	if fired(ch, 50*time.Millisecond) {
		t.Fatal("a write with no Wake fired the signal, after a statement with Wake failed on the connection")
	}
}

// The mark of a statement that group commit runs on another connection goes
// with it, also when the statement that leads the batch has none.
func TestQueueSignalFollower(t *testing.T) {
	db := mOpen(t, mPath(t)+asSQLite)
	mExec(t, db, `CREATE TABLE t (x)`)
	s := signalOf(t, db)
	holder, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	mExec(t, holder, `INSERT INTO t VALUES (?)`, 0)
	_, ch := s.Wait()
	var wg sync.WaitGroup
	wg.Go(func() { mExec(t, db, `INSERT INTO t VALUES (?)`, 1) }) // first in the queue: it leads
	for waiting() < 1 {
		time.Sleep(time.Millisecond)
	}
	wg.Go(func() { mExec(t, db, `INSERT INTO t VALUES (?)`, 2, queuehook.Wake{}) })
	for waiting() < 2 {
		time.Sleep(time.Millisecond)
	}
	if fired(ch, 20*time.Millisecond) {
		t.Fatal("signal before the statement ran")
	}
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	if !fired(ch, time.Second) {
		t.Fatal("no signal for a marked statement that followed an unmarked one")
	}
	wg.Wait()
}

// The driver lets go of the signal of a file once nothing holds it: no queue
// and no connection of the file. A program that opens many files, with a
// queue on each, does not keep a signal for each of them until it exits, and
// a file made later in the place of one of them, which can get the same
// inode, does not get its signal.
func TestQueueSignalLetGo(t *testing.T) {
	path := mPath(t)
	file := func() os.FileInfo {
		db := mOpen(t, path+asSQLite)
		mExec(t, db, `CREATE TABLE t (x)`)
		signalOf(t, db)
		if !signalKept(path) {
			t.Fatal("no signal kept for the file")
		}
		file, err := fileOf(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		return file
	}()
	waitLetGo(t, file)
}

// waitLetGo waits until the driver keeps no signal of files, running the
// GC, and fails the test after 5 seconds.
func waitLetGo(t *testing.T, files ...os.FileInfo) {
	t.Helper()
	kept := func() int {
		writeLocks.Lock()
		defer writeLocks.Unlock()
		n := 0
		for _, fs := range writeLocks.signals {
			for _, f := range files {
				if os.SameFile(fs.file, f) {
					n++
				}
			}
		}
		return n
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		runtime.GC()
		n := kept()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d signals that nothing holds are still kept", n, len(files))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// signalKept says whether the driver keeps a signal for the file at path.
func signalKept(path string) bool {
	file, err := fileOf(path)
	if err != nil {
		return false
	}
	writeLocks.Lock()
	defer writeLocks.Unlock()
	for _, fs := range writeLocks.signals {
		if os.SameFile(fs.file, file) {
			return true
		}
	}
	return false
}

// The signal of a file that a queue holds is the one its write lock fires,
// also when the write lock was made by an ATTACH of the file to another
// database, at a moment the file had no connection of its own.
func TestQueueSignalAttach(t *testing.T) {
	path := mPath(t)
	db := mOpen(t, path+asSQLite)
	mExec(t, db, `CREATE TABLE t (x)`)
	s := signalOf(t, db)
	db.SetMaxIdleConns(0) // every connection of the file closes as it is given back
	mExec(t, db, `SELECT 1`)
	other := mOpen(t, filepath.Join(t.TempDir(), "o.db")+asSQLite)
	other.SetMaxOpenConns(1)
	mExec(t, other, `ATTACH ? AS f`, path)
	db.SetMaxIdleConns(2)
	_, ch := s.Wait()
	mExec(t, db, `INSERT INTO t VALUES (1)`, queuehook.Wake{})
	if !fired(ch, time.Second) {
		t.Fatal("no signal after the write lock of the file came from an ATTACH")
	}
}

// Signals that nothing holds are let go also while other files keep being
// looked up: looking up the signal of one file keeps no other alive.
func TestQueueSignalLetGoWhileLooking(t *testing.T) {
	dir := t.TempDir()
	fileAt := func(name string) os.FileInfo {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		file, err := fileOf(path)
		if err != nil {
			t.Fatal(err)
		}
		return file
	}
	var dropped []os.FileInfo
	var held []*queuehook.Signal
	for i := range 50 {
		file := fileAt(fmt.Sprintf("q%d.db", i))
		writeLocks.Lock()
		held = append(held, signalOfFile(file))
		writeLocks.Unlock()
		dropped = append(dropped, file)
	}
	looked := fileAt("looked.db")
	stop := make(chan struct{})
	looking := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			writeLocks.Lock()
			findSignal(looked)
			writeLocks.Unlock()
			if i == 0 {
				close(looking)
			}
		}
	})
	defer func() {
		close(stop)
		wg.Wait()
	}()
	// The signals are let go only once the lookups run.
	<-looking
	runtime.KeepAlive(held)
	waitLetGo(t, dropped...)
}

// A file can have two signals on the list for a moment: one the GC freed,
// whose cleanup has not run yet, and a new one that a queue holds. The
// cleanup of the freed one takes only its own off the list.
func TestQueueSignalTwoEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.db")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := fileOf(path)
	if err != nil {
		t.Fatal(err)
	}
	count := func() int { // writeLocks is held
		n := 0
		for _, fs := range writeLocks.signals {
			if os.SameFile(fs.file, file) {
				n++
			}
		}
		return n
	}
	for round := range 50 {
		writeLocks.Lock()
		signalOfFile(file)
		// The cleanup of that signal waits for writeLocks, held here.
		runtime.GC()
		if findSignal(file) != nil {
			writeLocks.Unlock()
			t.Fatalf("round %d: the signal that nothing holds was not freed", round)
		}
		s := signalOfFile(file)
		writeLocks.Unlock()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			writeLocks.Lock()
			n, got := count(), findSignal(file)
			writeLocks.Unlock()
			if got != s {
				t.Fatalf("round %d: the signal of the file is %p, the queue holds %p", round, got, s)
			}
			if n == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("round %d: %d signals of the file kept", round, n)
			}
		}
		runtime.KeepAlive(s)
	}
	waitLetGo(t, file)
}

// Closing the database fires the signal of its file: a queue that waits
// looks again at once, and finds it closed.
func TestQueueSignalClose(t *testing.T) {
	db := mOpen(t, mPath(t))
	mExec(t, db, `CREATE TABLE t (x)`)
	s := signalOf(t, db)
	_, ch := s.Wait()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if !fired(ch, 50*time.Millisecond) {
		t.Fatal("no signal once the database closed")
	}
}
