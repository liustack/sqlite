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
	"testing"
	"time"

	"github.com/liustack/sqlite/internal/replhook"
)

// leased gives the database name a lease file whose deadline is an hour
// ahead, as a replicator that holds the lease of its replica does, and
// returns it.
func leased(t *testing.T, name string) *replhook.LeaseFile {
	t.Helper()
	if err := os.MkdirAll(name+"-replica", 0o755); err != nil {
		t.Fatal(err)
	}
	f, ok, err := replhook.OpenLease(name, true)
	if err != nil || !ok {
		t.Fatalf("OpenLease: %v, %v", ok, err)
	}
	f.Set(replhook.Clock()+int64(time.Hour), 1, replhook.Clock(), false)
	if err := replhook.SetLease(name, f); err != nil {
		t.Fatal(err)
	}
	f.Release() // the driver keeps its own
	return f
}

// expire ends the lease of f, as when it was last renewed 26 seconds ago.
func expire(f *replhook.LeaseFile) {
	now := replhook.Clock()
	f.Set(now-int64(time.Second), 1, now-int64(26*time.Second), false)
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

	f.Set(replhook.Clock()+int64(time.Hour), 1, replhook.Clock(), false)
	mExec(t, db, `INSERT INTO t VALUES (4)`)
	if n := countRows(t, db); n != 2 {
		t.Fatalf("%d rows once renewed, want 2", n)
	}

	f.Set(0, 2, replhook.Clock(), true)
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

// Without a lease, a file has no lease file, its write lock no lease, and
// its connections no commit hook.
func TestNoLeaseNoGate(t *testing.T) {
	name := mPath(t)
	db := mOpen(t, name)
	mExec(t, db, `CREATE TABLE t (x)`)
	mExec(t, db, `INSERT INTO t VALUES (1)`)
	if _, err := os.Stat(replhook.LeaseFileName(name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lease file: %v", err)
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

// A connection follows the lease file of its file as it is now: once the
// lease file was ended and made again, a transaction of a connection that
// was open all along is refused by the new one, and a connection of a file
// whose lease ended has no commit hook from its next statement on.
func TestLeaseGateFollowsFile(t *testing.T) {
	ctx := context.Background()
	name := mPath(t)
	db := mOpen(t, name)
	db.SetMaxOpenConns(1)
	mExec(t, db, `CREATE TABLE t (x)`)
	leased(t, name)
	mExec(t, db, `INSERT INTO t VALUES (1)`)
	if err := replhook.RemoveLease(name); err != nil {
		t.Fatal(err)
	}
	mExec(t, db, `INSERT INTO t VALUES (2)`)
	countRows(t, db) // the next statement drops the hook
	l := lockOf(t, name)
	writeLocks.Lock()
	for _, c := range l.conns {
		if c.leased != nil {
			t.Error("a connection keeps the commit hook of a lease that ended")
		}
	}
	writeLocks.Unlock()
	f := leased(t, name)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO t VALUES (3)`); err != nil {
		t.Fatal(err)
	}
	expire(f)
	wantLeaseLost(t, "the commit under the new lease file", tx.Commit())
	if n := countRows(t, db); n != 2 {
		t.Fatalf("%d rows, want 2", n)
	}
}

// A deadline written on another boot of the machine, or in another time
// namespace, says nothing of this clock: writes are refused.
func TestLeaseOtherBoot(t *testing.T) {
	name := mPath(t)
	db := mOpen(t, name)
	mExec(t, db, `CREATE TABLE t (x)`)
	f := leased(t, name)
	mExec(t, db, `INSERT INTO t VALUES (1)`)
	f.SetBoot(f.Boot() + 1)
	_, err := db.Exec(`INSERT INTO t VALUES (2)`)
	wantLeaseLost(t, "a write under a deadline of another boot", err)
}

// RemoveLease ends a lease file without mapping it: on windows a mapped
// file cannot be deleted.
func TestRemoveLeaseNoMap(t *testing.T) {
	name := mPath(t)
	if err := os.MkdirAll(name+"-replica", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replhook.LeaseFileName(name), make([]byte, 64), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := replhook.RemoveLease(name); err != nil {
		t.Fatal(err)
	}
	if replhook.Mapped(name) {
		t.Fatal("RemoveLease mapped the lease file")
	}
	if _, err := os.Stat(replhook.LeaseFileName(name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the lease file: %v", err)
	}
}

// A lease file is mapped while something of the process uses it: once the
// last connection of its database closed, it is not, and windows lets it
// be deleted.
func TestLeaseUnmappedOnClose(t *testing.T) {
	name := mPath(t)
	db, err := sql.Open("sqlite", name)
	if err != nil {
		t.Fatal(err)
	}
	mExec(t, db, `CREATE TABLE t (x)`)
	leased(t, name)
	mExec(t, db, `SELECT 1`)
	if !replhook.Mapped(name) {
		t.Fatal("not mapped while the database is open")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if replhook.Mapped(name) {
		t.Fatal("still mapped once the database closed")
	}
	if err := os.Remove(replhook.LeaseFileName(name)); err != nil {
		t.Fatal(err)
	}
}
