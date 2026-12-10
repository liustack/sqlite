// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/liustack/sqlite/internal/queuehook"
)

// pollerOf is the poller of the file at path, nil for none.
func pollerOf(t *testing.T, path string) *poller {
	t.Helper()
	file, err := fileOf(path)
	if err != nil {
		t.Fatal(err)
	}
	writeLocks.Lock()
	defer writeLocks.Unlock()
	if l := findWriteLock(file); l != nil {
		return l.poll
	}
	return nil
}

// waitReads waits until p read n times, and fails the test after 5 seconds.
func waitReads(t *testing.T, p *poller, n int64) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); p.reads.Load() < n; {
		if time.Now().After(deadline) {
			t.Fatalf("the poller read %d times in 5s, want %d", p.reads.Load(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// waitStopped waits until p runs no timer, and fails the test after 5
// seconds.
func waitStopped(t *testing.T, p *poller) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; {
		p.mu.Lock()
		running := p.running
		p.mu.Unlock()
		if !running {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the poller still runs its timer 5s after no one watches")
		}
		time.Sleep(time.Millisecond)
	}
}

// watched gives the signal of the file at path, which the test watches
// until it ends, and its poller, once it has read past the read that fires
// as it opens its connection.
func watched(t *testing.T, db *sql.DB, path string) (*queuehook.Signal, *poller) {
	t.Helper()
	s := signalOf(t, db)
	t.Cleanup(s.Watch())
	p := pollerOf(t, path)
	waitReads(t, p, 2)
	return s, p
}

// The journal modes a poller is tested in: WAL, and a rollback journal,
// where SQLite reads the change of the file from its header.
var pollModes = []struct{ name, dsn string }{
	{"wal", ""},
	{"rollback journal", asSQLite},
}

// While someone watches the signal of a file, a commit of another process
// fires it within 300ms: the driver's, and the sqlite3 shell's. What it
// committed can be read once it fired. No read that finds nothing new
// fires it.
func TestPollOtherProcess(t *testing.T) {
	for _, m := range pollModes {
		for _, kind := range peerKinds() {
			t.Run(m.name+", "+kind, func(t *testing.T) {
				path := mPath(t)
				db := mOpen(t, path+m.dsn)
				mExec(t, db, `CREATE TABLE t (x)`)
				peer := startPeer(t, kind, path)
				if kind == "sqlite3" {
					peer.up()
				}
				s, p := watched(t, db, path)
				for i := range 5 {
					// A read that met the lock of the commit before fired, and
					// the next one that found the commit fired again: two reads
					// later both are past.
					waitReads(t, p, p.reads.Load()+2)
					_, ch := s.Wait()
					if fired(ch, 3*pollEvery) {
						t.Fatal("fired with no commit")
					}
					peer.do(fmt.Sprintf(`INSERT INTO t VALUES (%d)`, i))
					if !fired(ch, 300*time.Millisecond) {
						t.Fatalf("insert %d of the other process: no signal within 300ms", i)
					}
					if n := mCount(t, db, `SELECT count(*) FROM t`); n != i+1 {
						t.Fatalf("%d rows once the signal fired, want %d", n, i+1)
					}
				}
			})
		}
	}
}

// With no one watching, the poller reads nothing and runs no timer: before
// anyone watched, and once the last one stopped.
func TestPollNoReadsUnwatched(t *testing.T) {
	path := mPath(t)
	db := mOpen(t, path)
	mExec(t, db, `CREATE TABLE t (x)`)
	s := signalOf(t, db)
	p := pollerOf(t, path)
	peer := startPeer(t, "driver", path)
	peer.do(`INSERT INTO t VALUES (1)`)
	time.Sleep(3 * pollEvery)
	if n := p.reads.Load(); n != 0 {
		t.Fatalf("%d reads before anyone watched", n)
	}
	a, b := s.Watch(), s.Watch()
	waitReads(t, p, 2)
	a()
	a() // a second call does nothing
	n := p.reads.Load()
	waitReads(t, p, n+1)
	b()
	waitStopped(t, p)
	n = p.reads.Load()
	peer.do(`INSERT INTO t VALUES (2)`)
	time.Sleep(5 * pollEvery)
	if m := p.reads.Load(); m != n {
		t.Fatalf("%d reads with no one watching", m-n)
	}
	waitStopped(t, p)
}

// A commit made while no one watched fires the signal once someone does:
// while the poller stood still with its connection open, and before it had
// one.
func TestPollMissesNothing(t *testing.T) {
	for _, m := range pollModes {
		t.Run(m.name+", stood still", func(t *testing.T) {
			path := mPath(t)
			db := mOpen(t, path+m.dsn)
			mExec(t, db, `CREATE TABLE t (x)`)
			s := signalOf(t, db)
			p := pollerOf(t, path)
			done := s.Watch()
			waitReads(t, p, 2)
			done()
			waitStopped(t, p)
			// Started again with no commit, it does not fire: the first read
			// compares with the last one.
			_, ch := s.Wait()
			done = s.Watch()
			if fired(ch, 3*pollEvery) {
				t.Fatal("fired as someone watched again, with no commit")
			}
			done()
			waitStopped(t, p)
			peer := startPeer(t, "driver", path)
			_, ch = s.Wait()
			peer.do(`INSERT INTO t VALUES (1)`)
			t.Cleanup(s.Watch())
			if !fired(ch, 300*time.Millisecond) {
				t.Fatal("a commit while no one watched: no signal once someone does")
			}
		})
		t.Run(m.name+", first read", func(t *testing.T) {
			path := mPath(t)
			db := mOpen(t, path+m.dsn)
			mExec(t, db, `CREATE TABLE t (x)`)
			s := signalOf(t, db)
			peer := startPeer(t, "driver", path)
			_, ch := s.Wait()
			peer.do(`INSERT INTO t VALUES (1)`)
			t.Cleanup(s.Watch())
			if !fired(ch, 300*time.Millisecond) {
				t.Fatal("a commit before the poller opened its connection: no signal once someone watches")
			}
		})
	}
}

// A checkpoint that starts the WAL over, as TRUNCATE does, fires the signal
// at most once, and a commit after it fires it again.
func TestPollTruncate(t *testing.T) {
	path := mPath(t)
	db := mOpen(t, path)
	mExec(t, db, `CREATE TABLE t (x)`)
	for i := range 100 {
		mExec(t, db, `INSERT INTO t VALUES (?)`, i)
	}
	s, _ := watched(t, db, path)
	for range 3 {
		before, _ := s.Wait()
		// The poller holds no snapshot that keeps the WAL from starting over.
		var busy, log, done int
		if err := db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &log, &done); err != nil || busy != 0 || log != 0 {
			t.Fatalf("PRAGMA wal_checkpoint(TRUNCATE): busy %d, log %d, %v", busy, log, err)
		}
		time.Sleep(5 * pollEvery)
		after, _ := s.Wait()
		if after-before > 1 {
			t.Fatalf("a TRUNCATE checkpoint fired the signal %d times", after-before)
		}
		t.Logf("fired %d times", after-before)
	}
	peer := startPeer(t, "driver", path)
	_, ch := s.Wait()
	peer.do(`INSERT INTO t VALUES (1)`)
	if !fired(ch, 300*time.Millisecond) {
		t.Fatal("no signal for a commit after the checkpoints")
	}
}

// A read that finds the file locked fires the signal: something may have
// changed. In a rollback journal mode a process that holds the file
// EXCLUSIVE, before it commits, keeps every reader out.
func TestPollBusy(t *testing.T) {
	path := mPath(t)
	db := mOpen(t, path+asSQLite)
	mExec(t, db, `CREATE TABLE t (x)`)
	s, _ := watched(t, db, path)
	peer := startPeer(t, "driver", path)
	_, ch := s.Wait()
	if out := peer.do(`BEGIN EXCLUSIVE`); out != "" {
		t.Fatal(out)
	}
	if !fired(ch, 300*time.Millisecond) {
		t.Fatal("no signal while another process holds the file EXCLUSIVE")
	}
	peer.do(`COMMIT`)
}

// The connection of the poller closes before the last one of the program,
// which then checkpoints the WAL and deletes it as SQLite does. The poller
// opens it again for the next connection of the file. It runs no init of
// the program.
func TestPollClosesFirst(t *testing.T) {
	path := mPath(t)
	inits := 0
	c, err := NewConnector("file:"+filepath.ToSlash(path), WithInit(func(context.Context, InitConn) error {
		inits++
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(c)
	defer db.Close()
	db.SetMaxOpenConns(1)
	mExec(t, db, `CREATE TABLE t (x)`)
	s, p := watched(t, db, path)
	if inits != 1 {
		t.Fatalf("%d inits, want 1, of the connection of the program", inits)
	}
	db.SetMaxIdleConns(0) // its connection closes as it is given back
	mExec(t, db, `INSERT INTO t VALUES (1)`)
	if _, err := os.Stat(path + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("the WAL once the last connection closed: %v", err)
	}
	// The next connection of the file has the poller of a new write lock,
	// which opens a connection of its own again.
	db.SetMaxIdleConns(1)
	mExec(t, db, `INSERT INTO t VALUES (2)`)
	if p2 := pollerOf(t, path); p2 == nil || p2 == p {
		t.Fatal("no new poller for the new write lock of the file")
	} else {
		p = p2
	}
	n := p.reads.Load()
	waitReads(t, p, n+2)
	_, ch := s.Wait()
	peer := startPeer(t, "driver", path)
	peer.do(`INSERT INTO t VALUES (3)`)
	if !fired(ch, 300*time.Millisecond) {
		t.Fatal("no signal after the connections of the file were all closed and opened again")
	}
	peer.stop() // it would keep the WAL
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("the WAL once the database closed: %v", err)
	}
}

// A database opened read-only (mode=ro) is watched as any other.
func TestPollReadOnly(t *testing.T) {
	path := mPath(t)
	w := mOpen(t, path)
	mExec(t, w, `CREATE TABLE t (x)`)
	w.Close()
	db := mOpen(t, "file:"+filepath.ToSlash(path)+"?mode=ro")
	mCount(t, db, `SELECT count(*) FROM t`)
	s, _ := watched(t, db, path)
	_, ch := s.Wait()
	peer := startPeer(t, "driver", path)
	peer.do(`INSERT INTO t VALUES (1)`)
	if !fired(ch, 300*time.Millisecond) {
		t.Fatal("a read-only database: no signal for a commit of another process")
	}
}

// A write that reaches the file as a database attached to another, which
// fires no signal as it ends, fires it within 300ms while someone watches.
func TestPollAttached(t *testing.T) {
	path := mPath(t)
	db := mOpen(t, path)
	mExec(t, db, `CREATE TABLE t (x)`)
	s, _ := watched(t, db, path)
	other := mOpen(t, filepath.Join(t.TempDir(), "o.db"))
	other.SetMaxOpenConns(1)
	mExec(t, other, `ATTACH ? AS f`, path)
	_, ch := s.Wait()
	mExec(t, other, `INSERT INTO f.t VALUES (1)`)
	if !fired(ch, 300*time.Millisecond) {
		t.Fatal("a write to the file attached to another database: no signal")
	}
}

// BenchmarkPollRead is one read of a poller that finds nothing new.
func BenchmarkPollRead(b *testing.B) {
	path := filepath.Join(b.TempDir(), "m.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t (x)`); err != nil {
		b.Fatal(err)
	}
	c, err := db.Conn(context.Background())
	if err != nil {
		b.Fatal(err)
	}
	var s *queuehook.Signal
	if err := c.Raw(func(dc any) (err error) {
		s, err = queuehook.Of(dc)
		return err
	}); err != nil {
		b.Fatal(err)
	}
	c.Close()
	file, err := fileOf(path)
	if err != nil {
		b.Fatal(err)
	}
	writeLocks.Lock()
	p := findWriteLock(file).poll
	writeLocks.Unlock()
	defer s.Watch()()
	for p.reads.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	for b.Loop() {
		p.read()
	}
}
