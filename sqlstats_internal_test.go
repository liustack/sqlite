// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"
	"unsafe"
)

// lockSQLReader holds the mutex of the reader of the counts, as a long
// SQLStats would, until unlock.
func lockSQLReader() (unlock func()) {
	r := sqlReg.Load()
	r.mu.Lock()
	return r.mu.Unlock
}

// While the reader holds its mutex, writes, batches of group commit, new
// texts past the bound and statements finalized by the thousand all go on:
// none of them waits for it. What they did is counted once it lets go.
func TestTrackSQLNoWaitOnReader(t *testing.T) {
	trackOn(t)
	const n = 16
	db := mOpen(t, mPath(t))
	mExec(t, db, "CREATE TABLE t(x)")
	mExec(t, db, schemaH)
	db.SetMaxIdleConns(n + 1)
	openAll(t, db, n+1)
	path := statsOf(t, db).path
	ResetSQLStats()
	const ins = "INSERT INTO t(x) VALUES (?)"
	mExec(t, db, ins, 0)
	mExec(t, db, "INSERT INTO h VALUES (1)")
	// Full, with texts no statement counts into any more.
	for i := range maxSQLEntries - 2 {
		var x int
		if err := db.QueryRow(fmt.Sprintf("SELECT %d", i)).Scan(&x); err != nil {
			t.Fatal(err)
		}
	}

	unlock := lockSQLReader()
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		queue(t, db, n, func(i int) error {
			_, err := db.Exec(ins, i)
			return err
		})
		// New texts, each finalized after its call: no room without the
		// reader's mutex, and more done statements than are left unfolded.
		for i := range 2 * maxPending {
			if _, err := db.Exec(fmt.Sprintf("INSERT INTO t(x) VALUES (%d)", i)); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("the writes waited for the reader")
	}
	unlock()
	locked = false

	r := SQLStats()
	s, ok := findSQL(r, path, ins)
	if !ok || s.Calls != n+1 || s.RowsChanged != n+1 || s.VMSteps == 0 {
		t.Errorf("merged: %+v", s)
	}
	o, ok := findSQL(r, path, otherSQL)
	if !ok || o.Calls != 2*maxPending {
		t.Errorf("other: %+v", o)
	}
	if len(r.Statements) > maxSQLEntries+1 {
		t.Errorf("%d texts", len(r.Statements))
	}
}

// TrackSQL off allocates nothing, and on nothing more per call once a
// statement counts: on the paths of the benchmarks Point, DirectPoint,
// Insert and DirectInsert.
func TestTrackSQLAllocs(t *testing.T) {
	t.Cleanup(func() { TrackSQL(os.Getenv(trackEnv) == "1") })
	db := mOpen(t, mPath(t))
	mExec(t, db, "CREATE TABLE items(id INTEGER PRIMARY KEY, name TEXT, score REAL, created INTEGER)")
	mExec(t, db, "WITH RECURSIVE n(v) AS (SELECT 1 UNION ALL SELECT v + 1 FROM n WHERE v < 100) INSERT INTO items SELECT v, 'item-' || v, v * 0.5, 1700000000 + v FROM n")
	const point = "SELECT id, name, score, created FROM items WHERE id = ?"
	const insert = "INSERT INTO items(name, score, created) VALUES (?, ?, ?)"
	ps, err := db.Prepare(point)
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	is, err := db.Prepare(insert)
	if err != nil {
		t.Fatal(err)
	}
	defer is.Close()
	var (
		id, created int64
		name        string
		score       float64
	)
	paths := []struct {
		name string
		f    func()
	}{
		{"Point", func() {
			if err := ps.QueryRow(7).Scan(&id, &name, &score, &created); err != nil {
				t.Fatal(err)
			}
		}},
		{"DirectPoint", func() {
			if err := db.QueryRow(point, 7).Scan(&id, &name, &score, &created); err != nil {
				t.Fatal(err)
			}
		}},
		{"Insert", func() {
			if _, err := is.Exec("name-0123456789abcd", 1.5, 1); err != nil {
				t.Fatal(err)
			}
		}},
		{"DirectInsert", func() {
			if _, err := db.Exec(insert, "name-0123456789abcd", 1.5, 1); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, p := range paths {
		TrackSQL(false)
		off := testing.AllocsPerRun(1000, p.f)
		TrackSQL(true)
		on := testing.AllocsPerRun(1000, p.f)
		t.Logf("%s: %v allocations off, %v on", p.name, off, on)
		if on != off {
			t.Errorf("%s: %v allocations off, %v on", p.name, off, on)
		}
	}
}

// What TrackSQL adds to the statement, its rows and a request of group
// commit keeps each in its size class: the stmt in 224 bytes, the rows in
// 48, and the request as it was.
func TestTrackSQLSizes(t *testing.T) {
	if n := unsafe.Sizeof(stmt{}); n > 224 {
		t.Errorf("stmt: %d bytes", n)
	}
	if n := unsafe.Sizeof(rows{}); n > 48 {
		t.Errorf("rows: %d bytes", n)
	}
	if n := unsafe.Sizeof(request{}); n != 144 {
		t.Errorf("request: %d bytes", n)
	}
}

// BenchmarkSQLStats is the time of SQLStats with the list full: 5000 texts.
func BenchmarkSQLStats(b *testing.B) {
	TrackSQL(true)
	ResetSQLStats()
	b.Cleanup(func() {
		TrackSQL(os.Getenv(trackEnv) == "1")
		ResetSQLStats()
	})
	db, err := sql.Open("sqlite", b.TempDir()+"/b.db")
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	for i := range maxSQLEntries {
		var x int
		if err := db.QueryRow(fmt.Sprintf("SELECT %d", i)).Scan(&x); err != nil {
			b.Fatal(err)
		}
	}
	if n := len(SQLStats().Statements); n != maxSQLEntries {
		b.Fatalf("%d texts", n)
	}
	for b.Loop() {
		SQLStats()
	}
}

// A statement that comes to count its text while the reader evicts the
// entry of that text (between its mark and its delete, as a reader the
// scheduler stopped there) does not wait for the reader, counts its calls
// under "(other)", and leaves pending as what the reader can fold.
func TestTrackSQLArmWhileEvicting(t *testing.T) {
	trackOn(t)
	db := mOpen(t, mPath(t))
	sc, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	sc.Raw(func(dc any) error {
		c := dc.(*conn)
		p, text, err := c.prepareOne(t.Context(), "SELECT 1")
		if err != nil {
			t.Fatal(err)
		}
		s := newStmt(c, p, text, false)
		reg := sqlReg.Load()
		e := reg.entry(keyOf(c.wl.path, text), false)
		e.state.Store(entryEvicting) // the reader's mark, after it saw no tracker
		armed := make(chan *tracker, 1)
		go func() { armed <- s.arm() }()
		var tr *tracker
		select {
		case tr = <-armed:
		case <-time.After(5 * time.Second):
			t.Fatal("the statement waited for the reader")
		}
		// The reader goes on: it lets the entry go.
		reg.entries.CompareAndDelete(e.key, e)
		reg.count.Add(-1)
		reg.bytes.Add(-int64(len(e.key.sql)))
		e.state.Store(entryEvicted)

		if _, err := s.query(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		s.count(tr, clock(), 0, 0, 1, 0, false)
		s.rows.Close()
		s.Close()
		r := SQLStats()
		if n := reg.pending.Load(); n != 0 {
			t.Errorf("pending %d after the reader folded all", n)
		}
		if o, ok := findSQL(r, c.wl.path, otherSQL); !ok || o.Calls != 1 {
			t.Errorf("the call went missing: %+v", r.Statements)
		}
		return nil
	})
}

// A connection that holds the write lock (here in a transaction) never lets
// texts go to make room for its own: the writers that wait would wait for
// that too. Its new text counts under "(other)".
func TestTrackSQLNoEvictHoldingLock(t *testing.T) {
	trackOn(t)
	db := mOpen(t, mPath(t))
	mExec(t, db, "CREATE TABLE t(x)")
	path := statsOf(t, db).path
	ResetSQLStats()
	for i := range maxSQLEntries {
		var x int
		if err := db.QueryRow(fmt.Sprintf("SELECT %d", i)).Scan(&x); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	const sel = "SELECT 'in the transaction'"
	var x string
	if err := tx.QueryRow(sel).Scan(&x); err != nil {
		t.Fatal(err)
	}
	r := SQLStats()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if r.Evicted != 0 {
		t.Errorf("%d texts let go by a connection holding the write lock", r.Evicted)
	}
	if o, ok := findSQL(r, path, otherSQL); !ok || o.Calls != 1 {
		t.Errorf("other: %+v", o)
	}
	// Outside the lock, room is made, once no fold holds the reader's mutex.
	waitFold(t)
	if err := db.QueryRow("SELECT 'outside'").Scan(&x); err != nil {
		t.Fatal(err)
	}
	if r := SQLStats(); r.Evicted == 0 {
		t.Error("no room made outside the lock")
	}
}

// Finalized statements are folded off the path of any call: when many wait,
// a goroutine of its own folds them, also when the statements that finalized
// them could not (the reader's mutex was held, or they held the write lock).
func TestTrackSQLFoldLater(t *testing.T) {
	trackOn(t)
	db := mOpen(t, mPath(t))
	mExec(t, db, "CREATE TABLE t(x)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	unlock := lockSQLReader()
	for i := range 2 * maxPending {
		var x int
		if err := tx.QueryRow(fmt.Sprintf("SELECT %d", i)).Scan(&x); err != nil {
			unlock()
			t.Fatal(err)
		}
	}
	reg := sqlReg.Load()
	if n := reg.pending.Load(); n < maxPending {
		t.Errorf("pending %d", n)
	}
	unlock()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// One more statement finalized, by any connection, starts the fold.
	var x int
	if err := db.QueryRow("SELECT 'one more'").Scan(&x); err == nil {
		t.Fatal("scanned text into an int")
	}
	deadline := time.Now().Add(5 * time.Second)
	for reg.pending.Load() > maxPending {
		if time.Now().After(deadline) {
			t.Fatalf("pending %d: nothing folded", reg.pending.Load())
		}
		time.Sleep(time.Millisecond)
	}
}

// A write merged into a batch counts its steps under its own text, also when
// the batch is the first to run it on its connection and the list is full:
// its caller's call holds the entry.
func TestTrackSQLMergedWhenFull(t *testing.T) {
	trackOn(t)
	const n = 16
	db := mOpen(t, mPath(t))
	mExec(t, db, "CREATE TABLE t(x)")
	mExec(t, db, schemaH)
	db.SetMaxIdleConns(n + 1)
	openAll(t, db, n+1)
	path := statsOf(t, db).path
	ResetSQLStats()
	const ins = "INSERT INTO t(x) VALUES (?)"
	mExec(t, db, ins, 0)
	mExec(t, db, "INSERT INTO h VALUES (1)")
	reg := sqlReg.Load()
	for i := 0; reg.count.Load() < maxSQLEntries; i++ {
		reg.entry(keyOf(path, fmt.Sprintf("SELECT %d", i)), false)
	}
	queue(t, db, n, func(i int) error {
		_, err := db.Exec(ins, i)
		return err
	})
	r := SQLStats()
	s, ok := findSQL(r, path, ins)
	if !ok || s.Calls != n+1 || s.VMSteps == 0 {
		t.Errorf("merged: %+v", s)
	}
	if o, ok := findSQL(r, path, otherSQL); ok && (o.Calls != 0 || o.VMSteps != 0) {
		t.Errorf("other: %+v", o)
	}
	if r.Evicted != 0 {
		t.Errorf("%d evicted", r.Evicted)
	}
	if statsOf(t, db).stats.merged.Load() == 0 {
		t.Error("nothing merged")
	}
}
