// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// In a rollback journal mode a writer holds the file exclusively for the
// whole of its commit, and writers that commit one after another leave it
// free for some microseconds in between. A connection that reads the file
// for the first time needs it then: it waits its turn among the writers,
// and does not sleep in the hope of waking in such a gap. fullfsync makes a
// commit as slow on darwin as it is on other disks. Every
// connection that can write reads the file as it opens, for the journal
// mode: with none in the DSN the file is in WAL mode, where that waits for
// no writer.
func TestOpenBesideWriters(t *testing.T) {
	for _, tc := range []struct{ name, params string }{
		// The PRAGMA reads the schema as the connection opens.
		{"pragma", "?_pragma=journal_mode(PERSIST)&_pragma=fullfsync(1)"},
		// The DSN names no journal mode: the connection asks for WAL as it
		// opens, which reads the file.
		{"default", "?_pragma=fullfsync(1)"},
	} {
		t.Run(tc.name, func(t *testing.T) { openBesideWriters(t, tc.params, 0) })
	}
}

// With every core busy, the writers win each race for the gap between two
// commits: a connection that waited for such a gap to read the file as it
// opened lost it about each time, for half its busy timeout. Its turn among
// the writers does not depend on the scheduler.
func TestOpenBesideWritersBusyCores(t *testing.T) {
	for _, procs := range []int{1, 2, 4} {
		t.Run(fmt.Sprint(procs), func(t *testing.T) {
			defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(procs))
			openBesideWriters(t, "?_pragma=journal_mode(PERSIST)&_pragma=fullfsync(1)", 8)
		})
	}
}

// openBesideWriters opens 20 connections, one after the other, to a file
// of the DSN params that 8 writers write to all the time, with spin
// goroutines that keep a core busy each. A connection that waits its turn
// among the writers opens after a few of their batches: the count of the
// writes they finished meanwhile, which does not depend on how fast the
// disk is, says whether it was passed over. Without spin goroutines, each
// open and write also ends within 2s.
func openBesideWriters(t *testing.T, params string, spin int) {
	path := mPath(t)
	dsn := "file:" + path + params
	db := mOpen(t, dsn)
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(8)
	mExec(t, db, `CREATE TABLE t (x)`)
	rec := &record{}
	if spin == 0 {
		// The spin goroutines stall it all the time.
		rec.beat(t)
	}
	rec.io(t, filepath.Dir(path))
	var stop atomic.Bool
	var wg sync.WaitGroup
	defer wg.Wait()
	defer stop.Store(true)
	var mu sync.Mutex
	var wrote []time.Time // when each write of the writers returned
	for range 8 {
		wg.Go(func() {
			for !stop.Load() {
				if _, err := db.Exec(`INSERT INTO t VALUES (zeroblob(700))`); err != nil {
					t.Errorf("a writer: %v", err)
					return
				}
				mu.Lock()
				wrote = append(wrote, time.Now())
				mu.Unlock()
			}
		})
	}
	for range spin {
		wg.Go(func() {
			for x := 0; !stop.Load(); x++ {
			}
		})
	}
	ctx := context.Background()
	for i := range 20 {
		start := time.Now()
		fresh, err := sql.Open("sqlite", dsn)
		if err != nil {
			t.Fatal(err)
		}
		c, err := fresh.Conn(ctx)
		if err != nil {
			fresh.Close()
			t.Fatalf("connection %d after %v: %v", i, time.Since(start), err)
		}
		opened := time.Now()
		_, err = c.ExecContext(ctx, `INSERT INTO t VALUES (0)`)
		c.Close()
		fresh.Close()
		if err != nil {
			t.Fatalf("connection %d after %v: %v", i, time.Since(start), err)
		}
		end := time.Now()
		mu.Lock()
		n, _ := wroteBetween(wrote, start, opened)
		all, stretch := wroteBetween(wrote, start, end)
		mu.Unlock()
		// The batch that runs as it comes, the one its writer runs from
		// the queue as it gives the lock back, and one led by a request
		// that came before it: 24 writes. One more batch for the writes
		// that committed before it came and returned after.
		if n > 32 {
			t.Fatalf("connection %d took %v to open: %d writes of the writers returned meanwhile, more than 4 batches of them\n%s", i, opened.Sub(start), n, rec.during(start, opened))
		}
		if spin == 0 && end.Sub(start) > 2*time.Second {
			// Writers that stopped too were held up by something else:
			// a stretch with no write as long as the wait.
			t.Fatalf("connection %d took %v to open and write: %d writes of the writers returned meanwhile, and the longest stretch with none was %v\n%s", i, end.Sub(start), all, stretch, rec.during(start, end))
		}
	}
}

// wroteBetween counts the times in wrote, which are in order, from start to
// end, and gives the longest stretch of that span with none of them.
func wroteBetween(wrote []time.Time, start, end time.Time) (n int, stretch time.Duration) {
	last := start
	for _, w := range wrote {
		if w.Before(start) || w.After(end) {
			continue
		}
		stretch = max(stretch, w.Sub(last))
		last = w
		n++
	}
	return n, max(stretch, end.Sub(last))
}

// A write transaction that has not started to commit keeps no reader out of
// a file in a rollback journal mode: a connection opens beside it, and
// reads, without waiting for it to end.
func TestOpenBesideOpenWrite(t *testing.T) {
	dsn := "file:" + mPath(t) + "?_pragma=journal_mode(PERSIST)"
	db := mOpen(t, dsn)
	mExec(t, db, `CREATE TABLE t (x)`)
	mExec(t, db, `INSERT INTO t VALUES (1)`)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO t VALUES (2)`); err != nil {
		t.Fatal(err)
	}
	fresh, err := sql.Open("sqlite", dsn+"&_pragma=busy_timeout(3000)")
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	start := time.Now()
	var n int
	if err := fresh.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil {
		t.Fatalf("after %v: %v", time.Since(start), err)
	}
	if n != 1 {
		t.Fatalf("read %d rows, want 1", n)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("took %v to open and read beside an open write transaction", d)
	}
}
