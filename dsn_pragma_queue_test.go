// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// A PRAGMA of the DSN that writes the file (user_version) runs as the
// connection opens, and the write lock of the driver is the one place where
// the writers of the process wait for each other. It must wait there too:
// off the queue it meets the writers at SQLite's lock, sleeps as SQLite's
// busy handler does and, beside writers that never pause, can wait its whole
// busy_timeout and fail with database is locked (about 2 opens in 100 beside
// 64 writers on a darwin laptop with synchronous=FULL).
func TestDSNPragmaWaitsInQueue(t *testing.T) {
	for _, pragma := range []string{"user_version(3)", "application_id(7)"} {
		t.Run(pragma, func(t *testing.T) {
			path := "file:" + mPath(t)
			db := mOpen(t, path)
			mExec(t, db, `CREATE TABLE t (x)`)
			ctx := context.Background()
			// A transaction of the process holds the write lock.
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.Exec(`INSERT INTO t VALUES (1)`); err != nil {
				t.Fatal(err)
			}
			opened := make(chan error, 1)
			go func() {
				fresh := mOpen(t, path+"?_pragma="+pragma)
				opened <- fresh.Ping()
			}()
			deadline := time.Now().Add(2 * time.Second)
			for waiting() == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if n := waiting(); n != 1 {
				t.Errorf("%d callers wait in the queue of the write lock while the connection runs PRAGMA %s, want 1: it did not take the lock", n, pragma)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-opened; err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Connections whose DSN has a PRAGMA that writes still merge: the PRAGMA is
// the same on every connection of the DSN, and does not take a connection
// out of group commit as a PRAGMA run by the program does.
func TestDSNPragmaKeepsMerging(t *testing.T) {
	path := mPath(t)
	db := mOpen(t, "file:"+path+"?_pragma=foreign_keys(1)&_pragma=user_version(3)")
	db.SetMaxOpenConns(32)
	db.SetMaxIdleConns(32)
	mExec(t, db, `CREATE TABLE t (x)`)
	const n = 16
	// Open every connection first, each with its PRAGMA run. A connection
	// that opens while the lock is held would wait for it as a writer does,
	// and holdWrites would count it among the n callers it waits for.
	conns := make([]*sql.Conn, n+1)
	for i := range conns {
		c, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		conns[i] = c
	}
	for _, c := range conns {
		c.Close()
	}
	before := dsnFileStats(t, path)
	release := holdWrites(t, db)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			if _, err := db.Exec(`INSERT INTO t VALUES (1)`); err != nil {
				t.Error(err)
			}
		})
	}
	release(n)
	wg.Wait()
	after := dsnFileStats(t, path)
	if merged := after.Writes.Merged - before.Writes.Merged; merged < 2 {
		t.Fatalf("%d writes merged of %d, want a batch of more than one (%d commits)", merged, n, after.Writes.Commits-before.Writes.Commits)
	}
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v != 3 {
		t.Fatalf("user_version is %d (%v), want 3", v, err)
	}
}

func dsnFileStats(t *testing.T, path string) FileStats {
	t.Helper()
	for _, f := range Stats().Files {
		if strings.HasSuffix(f.Path, filepath.Base(path)) {
			return f
		}
	}
	t.Fatalf("no stats for %s", path)
	return FileStats{}
}

// A connection that opens while a transaction of the program holds the write
// lock waits for it up to the busy timeout, and then fails: it does not hang,
// and does not run its PRAGMA unlocked.
func TestDSNPragmaBusyTimeout(t *testing.T) {
	path := "file:" + mPath(t)
	db := mOpen(t, path)
	mExec(t, db, `CREATE TABLE t (x)`)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO t VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	fresh := mOpen(t, path+"?_pragma=busy_timeout(300)&_pragma=user_version(3)")
	start := time.Now()
	err = fresh.Ping()
	took := time.Since(start)
	var e *Error
	if !errors.As(err, &e) || e.Code() != BUSY {
		t.Fatalf("the open got %v, want database is locked", err)
	}
	if took < 250*time.Millisecond || took > 2*time.Second {
		t.Fatalf("the open failed after %v, want about the busy timeout of 300ms", took)
	}
	// The context ends the wait too.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start = time.Now()
	if err := fresh.PingContext(ctx); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("with a context of 50ms the open got %v after %v", err, time.Since(start))
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := fresh.Ping(); err != nil {
		t.Fatalf("after the transaction ended: %v", err)
	}
}

// _pragma=journal_mode with no value only reads the mode ("leave the file as
// it is"), whatever SQLite says of the statement. It opens at once beside a
// write transaction, and does not queue for the write lock.
func TestDSNPragmaJournalModeReadsOnly(t *testing.T) {
	path := "file:" + mPath(t)
	db := mOpen(t, path)
	mExec(t, db, `CREATE TABLE t (x)`)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO t VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"journal_mode", "main.journal_mode"} {
		fresh := mOpen(t, path+"?_pragma=busy_timeout(5000)&_pragma="+p)
		start := time.Now()
		if err := fresh.Ping(); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if took := time.Since(start); took > time.Second {
			t.Fatalf("%s: the open took %v beside a write transaction, want it at once", p, took)
		}
	}
}
