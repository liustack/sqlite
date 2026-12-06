// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liustack/sqlite"
	"github.com/liustack/sqlite/internal/csqlite"
	"github.com/liustack/sqlite/internal/replhook"
)

// conns takes n connections of db at once, so that each is one of its own.
func conns(t *testing.T, db *sql.DB, n int) []*sql.Conn {
	t.Helper()
	var cs []*sql.Conn
	for range n {
		c, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		cs = append(cs, c)
	}
	return cs
}

// autoCheckpoint is what PRAGMA wal_autocheckpoint reads on c.
func autoCheckpoint(t *testing.T, c *sql.Conn) int {
	t.Helper()
	var n int
	if err := c.QueryRowContext(context.Background(), "PRAGMA wal_autocheckpoint").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Connections the driver has open when replication starts set themselves up
// for it before their next statement, as those opened after it, and back once
// it ends. A statement prepared before is prepared again, and refused when it
// would checkpoint.
func TestAttachOpenConnections(t *testing.T) {
	ctx := context.Background()
	name := filepath.Join(t.TempDir(), "x.db")
	db, err := sqlite.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cs := conns(t, db, 8)
	if _, err := cs[0].ExecContext(ctx, "CREATE TABLE t(x)"); err != nil {
		t.Fatal(err)
	}
	ckpt, err := cs[1].PrepareContext(ctx, "PRAGMA wal_checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	defer ckpt.Close()
	// Another file, with no write before.
	other := filepath.Join(t.TempDir(), "y.db")
	db2, err := sqlite.Open(other)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if err := db2.Ping(); err != nil {
		t.Fatal(err)
	}
	cs2 := conns(t, db2, 8)
	ckpt2, err := cs2[1].PrepareContext(ctx, "PRAGMA wal_checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	defer ckpt2.Close()

	var calls atomic.Int64
	detach, err := replhook.AttachOpen(ctx, realName(t, other), func(frames, salt uint32, limit int64) { calls.Add(1) }, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Before any change of the schema, which would have SQLite prepare it
	// again all the same.
	if _, err := ckpt2.ExecContext(ctx); !errors.Is(err, csqlite.ErrGuarded) {
		t.Errorf("PRAGMA wal_checkpoint prepared before: %v", err)
	}
	if _, err := cs2[0].ExecContext(ctx, "CREATE TABLE t(x)"); err != nil {
		t.Fatal(err)
	}
	for i, c := range cs2 {
		if n := autoCheckpoint(t, c); n != 0 {
			t.Errorf("connection %d: wal_autocheckpoint %d once replicated", i, n)
		}
		if _, err := c.ExecContext(ctx, "PRAGMA wal_checkpoint"); !errors.Is(err, csqlite.ErrGuarded) {
			t.Errorf("connection %d: PRAGMA wal_checkpoint: %v", i, err)
		}
		if _, err := c.ExecContext(ctx, "INSERT INTO t VALUES (?)", i); err != nil {
			t.Fatal(err)
		}
	}
	if n := calls.Load(); n < 9 {
		t.Errorf("committed called %d times for 9 writes", n)
	}
	detach()
	for i, c := range cs2 {
		if n := autoCheckpoint(t, c); n != 1000 {
			t.Errorf("connection %d: wal_autocheckpoint %d once no longer replicated", i, n)
		}
		if _, err := c.ExecContext(ctx, "PRAGMA wal_checkpoint"); err != nil {
			t.Errorf("connection %d: PRAGMA wal_checkpoint once no longer replicated: %v", i, err)
		}
	}
	if _, err := ckpt2.ExecContext(ctx); err != nil {
		t.Errorf("PRAGMA wal_checkpoint prepared before, once no longer replicated: %v", err)
	}
	// The file written before is refused, and its connections stay as
	// they were.
	if _, err := replhook.AttachOpen(ctx, realName(t, name), nil, nil); !errors.Is(err, replhook.ErrWritten) {
		t.Fatalf("attached a file written before: %v", err)
	}
	if _, err := ckpt.ExecContext(ctx); err != nil {
		t.Errorf("PRAGMA wal_checkpoint of a file not attached: %v", err)
	}
}

// The driver runs no checkpoint of a file once it is replicated, on a
// connection that was open before either.
func TestAttachOpenNoCheckpoints(t *testing.T) {
	ctx := context.Background()
	name := filepath.Join(t.TempDir(), "x.db")
	db, err := sqlite.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := conns(t, db, 1)[0]
	if _, err := c.ExecContext(ctx, "PRAGMA wal_autocheckpoint=2"); err != nil {
		t.Fatal(err)
	}
	detach, err := replhook.AttachOpen(ctx, realName(t, name), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer detach()
	before := fileStats(t, name).WAL.Checkpoints
	if _, err := c.ExecContext(ctx, "CREATE TABLE t(x)"); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		if _, err := c.ExecContext(ctx, "INSERT INTO t VALUES (randomblob(5000))"); err != nil {
			t.Fatal(err)
		}
	}
	if n := fileStats(t, name).WAL.Checkpoints - before; n != 0 {
		t.Fatalf("the driver ran %d checkpoints of a replicated file", n)
	}
}

// fileStats is what sqlite.Stats says of the file name.
func fileStats(t *testing.T, name string) sqlite.FileStats {
	t.Helper()
	path := realName(t, name)
	for _, f := range sqlite.Stats().Files {
		if f.Path == path {
			return f
		}
	}
	t.Fatalf("no stats for %s", path)
	return sqlite.FileStats{}
}

// A write of the program before replication starts makes AttachOpen fail,
// through any sql.DB and also once the write is long done. A PRAGMA of the
// DSN that writes as each connection opens is not a write of the program,
// nor is a write while the file was replicated.
func TestAttachOpenWritten(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	pragma := filepath.Join(dir, "pragma.db")
	db, err := sqlite.Open(pragma + "?_pragma=user_version(3)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conns(t, db, 4)
	detach, err := replhook.AttachOpen(ctx, realName(t, pragma), nil, nil)
	if err != nil {
		t.Fatalf("a DSN that writes user_version: %v", err)
	}
	// Written while replicated, then detached: not a write before.
	if _, err := db.Exec("CREATE TABLE t(x)"); err != nil {
		t.Fatal(err)
	}
	detach()
	detach, err = replhook.AttachOpen(ctx, realName(t, pragma), nil, nil)
	if err != nil {
		t.Fatalf("written only while replicated: %v", err)
	}
	detach()
	// Written once replication ended: a write before the next.
	if _, err := db.Exec("INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := replhook.AttachOpen(ctx, realName(t, pragma), nil, nil); !errors.Is(err, replhook.ErrWritten) {
		t.Fatalf("written after replication ended: %v", err)
	}

	for _, q := range []string{"CREATE TABLE t(x)", "PRAGMA user_version=7", "BEGIN; CREATE TABLE t(x); COMMIT"} {
		name := filepath.Join(t.TempDir(), "x.db")
		reader, err := sqlite.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := reader.Ping(); err != nil {
			t.Fatal(err)
		}
		writer, err := sql.Open("sqlite", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Exec(q); err != nil {
			t.Fatal(err)
		}
		writer.Close()
		if _, err := replhook.AttachOpen(ctx, realName(t, name), nil, nil); !errors.Is(err, replhook.ErrWritten) {
			t.Errorf("%s through another sql.DB: %v", q, err)
		}
		reader.Close()
	}

	// A write that changed nothing is not one.
	name := filepath.Join(dir, "nothing.db")
	db3, err := sqlite.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer db3.Close()
	if err := db3.Ping(); err != nil {
		t.Fatal(err)
	}
	if _, err := db3.Exec("BEGIN IMMEDIATE; ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if detach, err := replhook.AttachOpen(ctx, realName(t, name), nil, nil); err != nil {
		t.Errorf("a write that changed nothing: %v", err)
	} else {
		detach()
	}
}

// A file attached to a connection (ATTACH) is not replicated, nor one
// replicated already. AttachOpen runs held with the write lock held, and a
// held that fails leaves the file as it was.
func TestAttachOpenRefuses(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	name := filepath.Join(dir, "x.db")
	db, err := sqlite.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	path := realName(t, name)

	main, err := sqlite.Open(filepath.Join(dir, "main.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer main.Close()
	c := conns(t, main, 1)[0]
	if _, err := c.ExecContext(ctx, "ATTACH ? AS x", name); err != nil {
		t.Fatal(err)
	}
	if _, err := replhook.AttachOpen(ctx, path, nil, nil); err == nil {
		t.Fatal("replicated a file attached to a connection")
	}
	if _, err := c.ExecContext(ctx, "DETACH x"); err != nil {
		t.Fatal(err)
	}

	detach, err := replhook.AttachOpen(ctx, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := replhook.AttachOpen(ctx, path, nil, nil); err == nil {
		t.Fatal("attached twice")
	}
	detach()

	held := errors.New("held")
	done := make(chan error)
	_, err = replhook.AttachOpen(ctx, path, nil, func() error {
		go func() {
			_, err := db.Exec("CREATE TABLE t(x)")
			done <- err
		}()
		select {
		case <-done:
			t.Error("a write ran while held ran")
		case <-time.After(50 * time.Millisecond):
		}
		return held
	})
	if !errors.Is(err, held) {
		t.Fatalf("held failed: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := replhook.Lock(ctx, path); err == nil {
		t.Fatal("still attached after held failed")
	}
	// The write that waited for held ran once the file was detached again.
	if _, err := replhook.AttachOpen(ctx, path, nil, nil); !errors.Is(err, replhook.ErrWritten) {
		t.Fatalf("written once held failed: %v", err)
	}
}

// Close of the connector, which DB.Close calls, runs what Bind was given, of
// a database opened with sqlite.Open or sql.Open, once.
func TestConnectorClose(t *testing.T) {
	open := map[string]func(string) (*sql.DB, error){
		"sqlite.Open": func(name string) (*sql.DB, error) { return sqlite.Open(name) },
		"sql.Open":    func(name string) (*sql.DB, error) { return sql.Open("sqlite", name) },
	}
	for how, open := range open {
		t.Run(how, func(t *testing.T) {
			name := filepath.Join(t.TempDir(), "x.db")
			db, err := open(name)
			if err != nil {
				t.Fatal(err)
			}
			var ran, removed int
			var bind func(func() error) (func(), bool)
			c := conns(t, db, 1)[0]
			err = c.Raw(func(dc any) error {
				path, onClose, err := replhook.Bind(dc)
				if err != nil {
					return err
				}
				if path != realName(t, name) {
					t.Errorf("Bind: %s, want %s", path, realName(t, name))
				}
				onClose(func() error { ran++; return errors.New("closed") })
				remove, _ := onClose(func() error { removed++; return nil })
				remove()
				bind = onClose
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			c.Close()
			if err := db.Close(); err == nil || err.Error() != "closed" {
				t.Errorf("DB.Close: %v", err)
			}
			if ran != 1 || removed != 0 {
				t.Errorf("ran %d, removed ran %d", ran, removed)
			}
			// Once the pool closed, nothing more runs.
			if _, ok := bind(func() error { ran++; return nil }); ok {
				t.Error("onClose took a function after the pool closed")
			}
		})
	}
}

// Bind refuses a database in memory, one open read-only and one not in WAL
// mode.
func TestBindRefuses(t *testing.T) {
	name := filepath.Join(t.TempDir(), "x.db")
	db := openDB(t, name)
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	rollback := filepath.Join(t.TempDir(), "r.db") + "?_pragma=journal_mode(delete)"
	for _, dsn := range []string{":memory:", "file:" + filepath.ToSlash(name) + "?mode=ro", "", rollback} {
		db := openDB(t, dsn)
		c := conns(t, db, 1)[0]
		if err := c.Raw(func(dc any) error { _, _, err := replhook.Bind(dc); return err }); err == nil {
			t.Errorf("%q: bound", dsn)
		}
	}
	if _, _, err := replhook.Bind(struct{}{}); err == nil {
		t.Error("bound a connection of another driver")
	}
}

// BenchmarkPointReplicaOff runs a query by primary key on a file that is not
// replicated, which checks before each statement whether it is now.
func BenchmarkPointReplicaOff(b *testing.B) {
	name := filepath.Join(b.TempDir(), "x.db")
	db, err := sqlite.Open(name)
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT); WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM s WHERE i < 1000) INSERT INTO t SELECT i, 'v' FROM s"); err != nil {
		b.Fatal(err)
	}
	var v string
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if err := db.QueryRow("SELECT v FROM t WHERE id = ?", i%1000+1).Scan(&v); err != nil {
			b.Fatal(err)
		}
	}
}

// A write of the program counts for as long as the process runs, also once
// every connection of the file closed, and after replication of it ended.
func TestAttachOpenWrittenAfterClose(t *testing.T) {
	ctx := context.Background()
	name := filepath.Join(t.TempDir(), "x.db")
	db, err := sqlite.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(x)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = sqlite.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	if _, err := replhook.AttachOpen(ctx, realName(t, name), nil, nil); !errors.Is(err, replhook.ErrWritten) {
		t.Fatalf("written, closed and opened again: %v", err)
	}

	// Written once replication ended, with every connection closed after.
	other := filepath.Join(t.TempDir(), "y.db")
	db2, err := sqlite.Open(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := db2.Ping(); err != nil {
		t.Fatal(err)
	}
	detach, err := replhook.AttachOpen(ctx, realName(t, other), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	detach()
	if _, err := db2.Exec("CREATE TABLE t(x)"); err != nil {
		t.Fatal(err)
	}
	db2.Close()
	db2, err = sqlite.Open(other)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if err := db2.Ping(); err != nil {
		t.Fatal(err)
	}
	if _, err := replhook.AttachOpen(ctx, realName(t, other), nil, nil); !errors.Is(err, replhook.ErrWritten) {
		t.Fatalf("written after replication ended, closed and opened again: %v", err)
	}
}

// A connection whose first statement takes the write lock and changes
// nothing, beside frames another program left in the WAL, wrote nothing.
func TestAttachOpenNoWriteBesideWAL(t *testing.T) {
	ctx := context.Background()
	name := filepath.Join(t.TempDir(), "x.db")
	other, err := csqlite.Open(name, csqlite.OpenReadWrite|csqlite.OpenCreate|csqlite.OpenNoMutex, "")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	// Open, the other program keeps its frames in the WAL.
	if err := other.Exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE t(x); INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.Open(name + "?_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxIdleConns(0)
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE; ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	c.Close()
	detach, err := replhook.AttachOpen(ctx, realName(t, name), nil, nil)
	if err != nil {
		t.Fatalf("a write lock taken with no write: %v", err)
	}
	detach()
}

// A PRAGMA wal_autocheckpoint=N prepared on a connection open before
// replication started, and that ran nothing since, is refused, and leaves
// the setting as it was: SQLite applies it as it prepares it.
func TestAttachOpenPrepareAutoCheckpoint(t *testing.T) {
	ctx := context.Background()
	name := filepath.Join(t.TempDir(), "x.db")
	db, err := sqlite.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := conns(t, db, 1)[0]
	if n := autoCheckpoint(t, c); n != 1000 {
		t.Fatalf("wal_autocheckpoint %d", n)
	}
	detach, err := replhook.AttachOpen(ctx, realName(t, name), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	s, err := c.PrepareContext(ctx, "PRAGMA wal_autocheckpoint=50")
	if err == nil {
		s.Close()
	}
	if !errors.Is(err, csqlite.ErrGuarded) {
		t.Errorf("PRAGMA wal_autocheckpoint=50 prepared once replicated: %v", err)
	}
	if n := autoCheckpoint(t, c); n != 0 {
		t.Errorf("wal_autocheckpoint %d once replicated", n)
	}
	detach()
	if n := autoCheckpoint(t, c); n != 1000 {
		t.Errorf("wal_autocheckpoint %d once no longer replicated, 1000 before", n)
	}
}

// Each statement of an Exec is checked as it is prepared: one after
// replication started, while an earlier statement of the same Exec ran, is
// refused when it would checkpoint.
func TestAttachOpenExecStartsBetween(t *testing.T) {
	ctx := context.Background()
	name := filepath.Join(t.TempDir(), "x.db")
	var detach func()
	start := func([]driver.Value) (driver.Value, error) {
		d, err := replhook.AttachOpen(context.Background(), realName(t, name), nil, nil)
		if err != nil {
			return nil, err
		}
		detach = d
		return int64(1), nil
	}
	cn, err := sqlite.NewConnector(name, sqlite.WithFunction("start_replication", 0, start))
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(cn)
	defer db.Close()
	c := conns(t, db, 1)[0]
	if err := c.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = c.ExecContext(ctx, "SELECT start_replication(); PRAGMA wal_checkpoint")
	if detach == nil {
		t.Fatal("replication did not start")
	}
	defer detach()
	if !errors.Is(err, csqlite.ErrGuarded) {
		t.Errorf("PRAGMA wal_checkpoint after replication started in the same Exec: %v", err)
	}
}
