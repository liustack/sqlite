// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The tests of this file have another process write the database while
// this one writes from 64 goroutines with no pause. A writer that holds the
// write lock of its process and finds SQLite's held is kept out by the
// other process, and looks again each millisecond (busy.go).
//
// Both processes commit with synchronous=NORMAL, which syncs at checkpoints
// only: with FULL each commit waits for a sync, as long as the disk of the
// machine takes, and the waits measured here would be the disk's.
const normalSync = "_pragma=synchronous(normal)"

// writers are goroutines that insert a row into s each, again and again,
// until end.
type writers struct {
	stop    chan struct{}
	wg      sync.WaitGroup
	writes  atomic.Int64
	locked  atomic.Int64
	slowest atomic.Int64 // the longest call, in nanoseconds
	failed  atomic.Value // the first error that is not "database is locked"
}

func startWriters(db *sql.DB, n int) *writers {
	w := &writers{stop: make(chan struct{})}
	for range n {
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			for {
				select {
				case <-w.stop:
					return
				default:
				}
				start := time.Now()
				_, err := db.Exec(`INSERT INTO s VALUES (1)`)
				d := int64(time.Since(start))
				for {
					m := w.slowest.Load()
					if d <= m || w.slowest.CompareAndSwap(m, d) {
						break
					}
				}
				var e *Error
				switch {
				case err == nil:
					w.writes.Add(1)
				case errors.As(err, &e) && e.Code() == BUSY:
					w.locked.Add(1)
				default:
					w.failed.CompareAndSwap(nil, err)
					return
				}
			}
		}()
	}
	return w
}

// end stops the writers and fails the test when one got an error other
// than "database is locked".
func (w *writers) end(t *testing.T) {
	t.Helper()
	close(w.stop)
	w.wg.Wait()
	if err := w.failed.Load(); err != nil {
		t.Fatalf("a writer of this process: %v", err)
	}
}

// A short transaction of another process gets the write lock within a
// short wait while this process writes with no pause. Before, its BEGIN
// IMMEDIATE slept as SQLite does, up to 100 ms at a time, and mostly woke
// while a writer of this process held the lock again: it waited seconds,
// and sometimes its whole busy timeout.
func TestOtherProcessGetsTheLock(t *testing.T) {
	path := mPath(t)
	db, err := Open("file:" + path + "?" + normalSync)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mExec(t, db, `CREATE TABLE s(x INTEGER)`)
	mExec(t, db, `CREATE TABLE c(x INTEGER)`)
	p := startPeerDSN(t, "driver", path, "file:"+path+"?"+normalSync)
	p.want(`SELECT count(*) FROM c`, "0")

	w := startWriters(db, 64)
	time.Sleep(300 * time.Millisecond)
	var waits []time.Duration
	for i := range 30 {
		start := time.Now()
		out := p.do(`BEGIN IMMEDIATE`)
		waits = append(waits, time.Since(start))
		if out != "" {
			t.Errorf("transaction %d of the other process: BEGIN IMMEDIATE: %s", i, out)
			continue
		}
		p.want(`INSERT INTO c VALUES (1)`, "")
		p.want(`COMMIT`, "")
		time.Sleep(20 * time.Millisecond)
	}
	w.end(t)
	slices.Sort(waits)
	t.Logf("the other process waited %v at the median, %v at most, for the write lock. This process wrote %d rows, got database is locked %d times, and its longest write took %v",
		waits[len(waits)/2], waits[len(waits)-1], w.writes.Load(), w.locked.Load(), time.Duration(w.slowest.Load()))
	if n := w.locked.Load(); n > 0 {
		t.Errorf("this process got database is locked %d times", n)
	}
	if longest := waits[len(waits)-1]; longest > 500*time.Millisecond {
		t.Errorf("the other process waited %v for the write lock", longest)
	}
}

// The other way round: another process writes one short transaction after
// the other with no pause, as a migration that fills a column row by row
// does, for 3 s. Neither process waits long. Before, whichever process got
// the lock kept it from one commit to the next: a writer of the other slept
// as SQLite does, up to 100 ms at a time, and mostly woke while the lock
// was held again, so it waited seconds or its whole busy timeout.
func TestOtherProcessBackToBack(t *testing.T) {
	path := mPath(t)
	db, err := Open("file:" + path + "?" + normalSync)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mExec(t, db, `CREATE TABLE s(x INTEGER)`)
	mExec(t, db, `CREATE TABLE c(x INTEGER)`)
	p := startPeerDSN(t, "driver", path, "file:"+path+"?"+normalSync)
	p.want(`SELECT count(*) FROM c`, "0")

	w := startWriters(db, 64)
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	var failed []string
	var slowest time.Duration
	n := 0
	for time.Since(start) < 3*time.Second {
		printed, d := p.many(`INSERT INTO c VALUES (1)`, 1000)
		failed = append(failed, printed...)
		slowest = max(slowest, d)
		n += 1000
	}
	took := time.Since(start)
	w.end(t)
	t.Logf("the other process wrote %d transactions in %v, %d failed, and its longest took about %v. This process wrote %d rows, got database is locked %d times, and its longest write took %v",
		n, took, len(failed), slowest, w.writes.Load(), w.locked.Load(), time.Duration(w.slowest.Load()))
	if len(failed) > 0 {
		t.Errorf("the other process: %d of its writes failed, the first with %s", len(failed), failed[0])
	}
	if slowest > 500*time.Millisecond {
		t.Errorf("a write of the other process took about %v", slowest)
	}
	if n := w.locked.Load(); n > 0 {
		t.Errorf("this process got database is locked %d times", n)
	}
	if d := time.Duration(w.slowest.Load()); d > 500*time.Millisecond {
		t.Errorf("a write of this process took %v", d)
	}
}

// A writer kept out by another process gives up once its busy timeout has
// passed on the clock, however often it looks: the time of its sleeps and
// of its tries in between counts. With a rollback journal the other process
// holds SQLite's PENDING lock here, and on windows each try for SHARED then
// sleeps 2 ms. This test guards how the wait is counted, not the polls: a
// writer that slept as SQLite does would also give up after 1 s (the
// other tests of this file and TestBusyWaitOtherProcess guard the polls).
func TestBusyTimeoutWithShortPolls(t *testing.T) {
	for _, tc := range []struct{ name, journal, begin string }{
		{"WAL", "WAL", "BEGIN IMMEDIATE"},
		{"rollback journal", "delete", "BEGIN EXCLUSIVE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := mPath(t)
			db := mOpen(t, "file:"+path+"?_pragma=busy_timeout(1000)&_pragma=journal_mode("+tc.journal+")")
			mExec(t, db, `CREATE TABLE s(x INTEGER)`)
			p := startPeer(t, "driver", path)
			p.want(tc.begin, "")
			start := time.Now()
			_, err := db.Exec(`INSERT INTO s VALUES (1)`)
			d := time.Since(start)
			p.want(`ROLLBACK`, "")
			var e *Error
			if !errors.As(err, &e) || e.Code() != BUSY {
				t.Fatalf("after %v: %v, want database is locked", d, err)
			}
			// How long a timer of 1 ms takes here: the sleeps of the wait above.
			var ticks []time.Duration
			for range 200 {
				s := time.Now()
				<-time.NewTimer(time.Millisecond).C
				ticks = append(ticks, time.Since(s))
			}
			slices.Sort(ticks)
			t.Logf("database is locked after %v with a busy timeout of 1 s. A timer of 1 ms took %v at the median, %v at the 90th percentile, %v at most",
				d, ticks[len(ticks)/2], ticks[len(ticks)*9/10], ticks[len(ticks)-1])
			if d < time.Second || d > 1100*time.Millisecond {
				t.Errorf("database is locked after %v, want 1s to 1.1s", d)
			}
		})
	}
}

// The connection that runs a batch of the queue holds the write lock of its
// process as a writer does, and looks again each millisecond while another
// process holds SQLite's (leading). Here the batch comes after a write that
// gave up, and begins while the other process still holds the lock.
func TestBatchPollsOtherProcess(t *testing.T) {
	path := mPath(t)
	db := mOpen(t, "file:"+path+"?"+normalSync)
	mExec(t, db, `CREATE TABLE s(x INTEGER)`)
	l := walLock(t, db)
	ctx := context.Background()
	w, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	var batchPolls atomic.Int64
	w.Raw(func(dc any) error {
		c := dc.(*conn)
		c.c.SetBusy(func(sleep time.Duration, late bool, interrupted <-chan struct{}) (bool, bool) {
			writing := c.writing
			again, polled := c.busyWait(sleep, late, interrupted)
			if polled && !writing {
				batchPolls.Add(1)
			}
			return again, polled
		}, c.noteLock)
		return nil
	})
	p := startPeer(t, "driver", path)
	p.want(`BEGIN IMMEDIATE`, "")
	gaveUp := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		_, err := w.ExecContext(ctx, `INSERT INTO s VALUES (1)`)
		gaveUp <- err
	}()
	// Two writes join the queue while that write waits.
	for start := time.Now(); !l.otherWrote.Load(); time.Sleep(time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("the write was not kept out by the other process")
		}
	}
	queued := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := db.Exec(`INSERT INTO s VALUES (2)`)
			queued <- err
		}()
	}
	for waiting() < 2 {
		if len(gaveUp) > 0 {
			t.Fatal("the write gave up before two writes joined the queue")
		}
		time.Sleep(time.Millisecond)
	}
	for start := time.Now(); batchPolls.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			p.want(`COMMIT`, "")
			t.Fatal("the batch did not look again each millisecond while the other process held the lock")
		}
	}
	p.want(`COMMIT`, "")
	if err := <-gaveUp; !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the write that gave up: %v, want the deadline", err)
	}
	for range 2 {
		if err := <-queued; err != nil {
			t.Errorf("a write of the batch: %v", err)
		}
	}
}
