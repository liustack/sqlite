// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liustack/sqlite/internal/replhook"
)

// leased gives the database name a gate whose deadline is an hour ahead, as
// a replicator that holds the lease of its replica does, and returns it.
func leased(t *testing.T, name string) *replhook.Gate {
	t.Helper()
	g := replhook.NewGate(name)
	g.Set(replhook.Clock()+int64(time.Hour), replhook.Clock(), false)
	if err := replhook.SetLease(name, g); err != nil {
		t.Fatal(err)
	}
	return g
}

// expire ends the lease of f, as when it was last renewed 26 seconds ago.
func expire(g *replhook.Gate) {
	now := replhook.Clock()
	g.Set(now-int64(time.Second), now-int64(26*time.Second), false)
}

func wantLeaseLost(t *testing.T, what string, err error) {
	t.Helper()
	var e *replhook.LeaseLostError
	if !errors.Is(err, replhook.ErrLeaseLost) || !errors.As(err, &e) {
		t.Fatalf("%s: %v, want a *LeaseLostError", what, err)
	}
}

func countRows(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(), `SELECT count(*) FROM t`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A write is refused once the lease of its file ended: at the write lock,
// and at the commit of a transaction that began before. Reads go on, and
// writes go on once the lease is renewed.
func TestLeaseRefusesWrites(t *testing.T) {
	ctx := context.Background()
	name := mPath(t)
	db := mOpen(t, name)
	mExec(t, db, `CREATE TABLE t (x)`)
	f := leased(t, name)
	mExec(t, db, `INSERT INTO t VALUES (1)`)

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO t VALUES (2)`); err != nil {
		t.Fatal(err)
	}
	expire(f)
	err = tx.Commit()
	wantLeaseLost(t, "a COMMIT after the lease ended", err)
	var e *replhook.LeaseLostError
	if errors.As(err, &e); e.Since < 25*time.Second || e.Taken {
		t.Errorf("Since %v, want 26s or so", e.Since)
	}
	if n := countRows(t, db); n != 1 {
		t.Fatalf("%d rows after the refused COMMIT, want 1", n)
	}
	_, err = db.Exec(`INSERT INTO t VALUES (3)`)
	wantLeaseLost(t, "a write after the lease ended", err)
	_, err = db.Exec(`CREATE TABLE u (x)`)
	wantLeaseLost(t, "DDL after the lease ended", err)
	if _, err := db.BeginTx(ctx, nil); err == nil {
		// BEGIN IMMEDIATE takes the write lock.
		t.Fatal("BEGIN IMMEDIATE after the lease ended went through")
	}
	if n := countRows(t, db); n != 1 {
		t.Fatalf("%d rows, want 1", n)
	}

	f.Set(replhook.Clock()+int64(time.Hour), replhook.Clock(), false)
	mExec(t, db, `INSERT INTO t VALUES (4)`)
	if n := countRows(t, db); n != 2 {
		t.Fatalf("%d rows once renewed, want 2", n)
	}

	f.Set(0, replhook.Clock(), true)
	_, err = db.Exec(`INSERT INTO t VALUES (5)`)
	wantLeaseLost(t, "a write after the lease was taken", err)
	if !errors.As(err, &e) || !e.Taken {
		t.Errorf("%v: want Taken", err)
	}
}

// A batch of group commit that commits once the lease ended is refused
// whole: each statement gets the error of the lease, and none stays.
func TestLeaseRefusesBatch(t *testing.T) {
	ctx := context.Background()
	name := mPath(t)
	db := mOpen(t, name)
	db.SetMaxOpenConns(20)
	mExec(t, db, `CREATE TABLE t (x)`)
	f := leased(t, name)
	// A transaction holds the write lock while the statements queue.
	hold, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	mExec(t, hold, `BEGIN IMMEDIATE`)
	const n = 8
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { _, errs[i] = db.Exec(`INSERT INTO t VALUES (?)`, i) })
	}
	l := lockOf(t, name)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		l.mu.Lock()
		queued := len(l.queue)
		l.mu.Unlock()
		if queued == n {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d statements queued, want %d", queued, n)
		}
	}
	expire(f)
	_, err = hold.ExecContext(ctx, `COMMIT`)
	wantLeaseLost(t, "the COMMIT of the holder", err)
	wg.Wait()
	for _, err := range errs {
		wantLeaseLost(t, "a statement of the batch", err)
	}
	if got := countRows(t, db); got != 0 {
		t.Fatalf("%d rows, want 0", got)
	}
}

// lockOf is the write lock of the file name.
func lockOf(t *testing.T, name string) *writeLock {
	t.Helper()
	file, err := fileOf(name)
	if err != nil {
		t.Fatal(err)
	}
	writeLocks.Lock()
	defer writeLocks.Unlock()
	l := findWriteLock(file)
	if l == nil {
		t.Fatal("no write lock")
	}
	return l
}

// Without a lease, a file has no gate, and its connections no commit hook.
func TestNoLeaseNoGate(t *testing.T) {
	name := mPath(t)
	db := mOpen(t, name)
	mExec(t, db, `CREATE TABLE t (x)`)
	mExec(t, db, `INSERT INTO t VALUES (1)`)
	if _, err := os.Stat(name + "-replica"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s-replica: %v, want none", name, err)
	}
	l := lockOf(t, name)
	l.mu.Lock()
	lease := l.lease
	l.mu.Unlock()
	if lease != nil {
		t.Fatal("a lease without one")
	}
	writeLocks.Lock()
	defer writeLocks.Unlock()
	for _, c := range l.conns {
		if c.leased != nil {
			t.Fatal("a connection with the commit hook of a lease")
		}
	}
}

// A connection follows the gate of its file as it is now: once the gate
// was taken away, a connection has no commit hook from its next statement
// on, and once another was given, a transaction of a connection open all
// along is refused by the new one.
func TestLeaseGateFollowsSetLease(t *testing.T) {
	ctx := context.Background()
	name := mPath(t)
	db := mOpen(t, name)
	db.SetMaxOpenConns(1)
	mExec(t, db, `CREATE TABLE t (x)`)
	expire(leased(t, name))
	if _, err := db.Exec(`INSERT INTO t VALUES (1)`); err == nil {
		t.Fatal("a write under an ended lease went through")
	}
	if err := replhook.SetLease(name, nil); err != nil {
		t.Fatal(err)
	}
	mExec(t, db, `INSERT INTO t VALUES (2)`)
	l := lockOf(t, name)
	writeLocks.Lock()
	for _, c := range l.conns {
		if c.leased != nil {
			t.Error("a connection keeps the commit hook of a gate taken away")
		}
	}
	writeLocks.Unlock()
	g := leased(t, name)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO t VALUES (3)`); err != nil {
		t.Fatal(err)
	}
	expire(g)
	wantLeaseLost(t, "the commit under the new gate", tx.Commit())
	if n := countRows(t, db); n != 1 {
		t.Fatalf("%d rows, want 1", n)
	}
}

// A renewal that writes a deadline ahead, as writes run beside it, never
// makes one of them fail: the deadline goes from one value to the next
// with nothing in between.
func TestLeaseRenewalKeepsWrites(t *testing.T) {
	name := mPath(t)
	db := mOpen(t, name)
	mExec(t, db, `CREATE TABLE t (x)`)
	g := leased(t, name)
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Go(func() {
		for !stop.Load() {
			now := replhook.Clock()
			g.Set(now+int64(time.Minute), now, false)
		}
	})
	errs := make(chan error, 4)
	for range 4 {
		wg.Go(func() {
			for end := time.Now().Add(time.Second); time.Now().Before(end); {
				if _, err := db.Exec(`INSERT INTO t VALUES (1)`); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	time.Sleep(1100 * time.Millisecond)
	stop.Store(true)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("a write as the lease renews: %v", err)
	}
}

// A regular file where the staging folder of a replicated database would
// be is nothing to a database that is not replicated: its writes go.
func TestPlainBesideReplicaFile(t *testing.T) {
	name := mPath(t)
	if err := os.WriteFile(name+"-replica", []byte("not a folder"), 0o644); err != nil {
		t.Fatal(err)
	}
	db := mOpen(t, name)
	mExec(t, db, `CREATE TABLE t (x)`)
	mExec(t, db, `INSERT INTO t VALUES (1)`)
}
