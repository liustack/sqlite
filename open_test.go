// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/liustack/sqlite"
)

// poolSize is the most connections a pool of Open has.
const poolSize = 128

func open(t *testing.T, dsn string, opts ...sqlite.Option) *sql.DB {
	t.Helper()
	db, err := sqlite.Open(dsn, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// Open gives a *sql.DB with the pool set, on a database that is ready.
func TestOpen(t *testing.T) {
	db := open(t, filePath(t, "o.db"))
	st := db.Stats()
	if st.MaxOpenConnections != poolSize {
		t.Errorf("at most %d connections, want %d", st.MaxOpenConnections, poolSize)
	}
	if got := journalMode(t, db); got != "wal" {
		t.Errorf("journal_mode is %s, want wal", got)
	}
	if _, err := db.Exec("CREATE TABLE stock(n); INSERT INTO stock VALUES (0)"); err != nil {
		t.Fatal(err)
	}
	// More goroutines than database/sql keeps idle connections for: none
	// is closed for being one too many.
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 20 {
				if err := buy(db); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if st := db.Stats(); st.MaxIdleClosed != 0 {
		t.Errorf("%d connections closed for being idle beyond the pool", st.MaxIdleClosed)
	}
	// What the program sets afterwards holds.
	db.SetMaxOpenConns(3)
	if st := db.Stats(); st.MaxOpenConnections != 3 {
		t.Errorf("after SetMaxOpenConns(3): %d", st.MaxOpenConnections)
	}
}

// A name that cannot be opened fails in Open, not at the first query.
func TestOpenFailsAtOnce(t *testing.T) {
	notADatabase := filePath(t, "zeros.db")
	if err := os.WriteFile(notADatabase, make([]byte, 8192), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dsn := range []string{
		filepath.ToSlash(filepath.Join(t.TempDir(), "no-such-dir", "x.db")),
		"file:x.db?_nope=1",
		"file:x.db?_txlock=sometimes",
		// SQLite would read the name up to the NUL byte.
		"file:x.db\x00?vfs=memdb",
		notADatabase,
	} {
		db, err := sqlite.Open(dsn)
		if err == nil {
			db.Close()
			t.Errorf("Open(%q) gave no error", dsn)
		}
	}
}

// A database that lives in one connection gets a pool of one, so that every
// call sees the same database.
func TestOpenPrivateDatabase(t *testing.T) {
	for _, dsn := range []string{":memory:", "", "file::memory:", "file:m?mode=memory"} {
		db := open(t, dsn)
		if _, err := db.Exec("CREATE TABLE stock(n); INSERT INTO stock VALUES (5)"); err != nil {
			t.Fatalf("%q: %v", dsn, err)
		}
		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() {
				var n int
				if err := db.QueryRowContext(context.Background(), "SELECT n FROM stock").Scan(&n); err != nil || n != 5 {
					t.Errorf("%q: read %d, %v: want the table every call made", dsn, n, err)
				}
			})
		}
		wg.Wait()
		if st := db.Stats(); st.MaxOpenConnections != 1 {
			t.Errorf("%q: at most %d connections, want 1", dsn, st.MaxOpenConnections)
		}
	}
}

// A memory database that connections share keeps the whole pool.
func TestOpenSharedMemoryDatabase(t *testing.T) {
	db := open(t, "file:/open-memdb?vfs=memdb")
	if st := db.Stats(); st.MaxOpenConnections != poolSize {
		t.Errorf("at most %d connections, want %d", st.MaxOpenConnections, poolSize)
	}
}

// Open takes the options NewConnector takes.
func TestOpenOptions(t *testing.T) {
	db := open(t, ":memory:", sqlite.WithFunction("twice", 1, func(args []driver.Value) (driver.Value, error) {
		return 2 * args[0].(int64), nil
	}))
	var n int
	if err := db.QueryRow("SELECT twice(21)").Scan(&n); err != nil || n != 42 {
		t.Fatalf("twice(21) is %d, %v", n, err)
	}
}

// A memdb database whose name has no slash in front lives in one
// connection, as ":memory:" does.
func TestOpenPrivateMemdb(t *testing.T) {
	db := open(t, "file:private-memdb?vfs=memdb")
	if st := db.Stats(); st.MaxOpenConnections != 1 {
		t.Errorf("at most %d connections, want 1", st.MaxOpenConnections)
	}
}

// The connections of a shared memory database see each other's tables.
func TestOpenSharedMemoryDatabaseIsShared(t *testing.T) {
	db := open(t, "file:/open-memdb-2?vfs=memdb")
	if _, err := db.Exec("CREATE TABLE stock(n); INSERT INTO stock VALUES (5)"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var conns []*sql.Conn
	for range 4 {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		conns = append(conns, c)
	}
	for _, c := range conns {
		var n int
		if err := c.QueryRowContext(ctx, "SELECT n FROM stock").Scan(&n); err != nil || n != 5 {
			t.Fatalf("read %d, %v", n, err)
		}
		c.Close()
	}
	// Transactions that read and then write wait their turn there too.
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 20 {
				if err := buy(db); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	var n int
	if err := db.QueryRow("SELECT n FROM stock").Scan(&n); err != nil || n != 5+16*20 {
		t.Fatalf("stock is %d, %v: want %d", n, err, 5+16*20)
	}
}

// OptimizePool gives a database that something else opened the pool of Open.
func TestOptimizePool(t *testing.T) {
	db := openDB(t, filePath(t, "s.db"))
	if err := sqlite.OptimizePool(db); err != nil {
		t.Fatal(err)
	}
	if st := db.Stats(); st.MaxOpenConnections != poolSize {
		t.Errorf("at most %d connections, want %d", st.MaxOpenConnections, poolSize)
	}
	mem := openDB(t, ":memory:")
	if err := sqlite.OptimizePool(mem); err != nil {
		t.Fatal(err)
	}
	if st := mem.Stats(); st.MaxOpenConnections != 1 {
		t.Errorf(":memory: at most %d connections, want 1", st.MaxOpenConnections)
	}
	// A database that cannot be opened: the error of the connection.
	bad := openDB(t, filepath.ToSlash(filepath.Join(t.TempDir(), "no-such-dir", "x.db")))
	if err := sqlite.OptimizePool(bad); err == nil {
		t.Error("OptimizePool of a database that cannot be opened gave no error")
	}
}

// Which memory databases the connections of a pool share is as SQLite has
// it: a memdb name of more than a slash, and no mode=memory.
func TestOpenWhichMemoryDatabasesAreShared(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		dsn    string
		shared bool
	}{
		{"file:/?vfs=memdb", false},
		{"file:/shared-1?mode=memory&vfs=memdb", false},
		{"file:shared-2?vfs=memdb", false},
		{"file:%2Fshared-3?vfs=memdb", true},
		{"file:///shared-4?vfs=memdb", true},
		{"file:/shared-5?vfs=memdb", true},
	} {
		db := open(t, c.dsn)
		want := 1
		if c.shared {
			want = poolSize
		}
		if st := db.Stats(); st.MaxOpenConnections != want {
			t.Errorf("%s: at most %d connections, want %d", c.dsn, st.MaxOpenConnections, want)
		}
		// What SQLite does with the name, on a pool of its own.
		raw := openDB(t, c.dsn)
		a, err := raw.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.ExecContext(ctx, "CREATE TABLE probe(x)"); err != nil {
			t.Fatal(err)
		}
		b, err := raw.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var n int
		sees := b.QueryRowContext(ctx, "SELECT count(*) FROM probe").Scan(&n) == nil
		a.Close()
		b.Close()
		if sees != c.shared {
			t.Errorf("%s: a second connection sees the table: %v, the test says %v", c.dsn, sees, c.shared)
		}
	}
}

// OptimizePool keeps a database in memory whatever the pool was told before.
func TestOptimizePoolKeepsAMemoryDatabase(t *testing.T) {
	db := openDB(t, ":memory:")
	db.SetConnMaxLifetime(20 * time.Millisecond)
	db.SetMaxIdleConns(0)
	if err := sqlite.OptimizePool(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE stock(n)"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := db.Exec("INSERT INTO stock VALUES (1)"); err != nil {
		t.Fatalf("after the old lifetime of a connection: %v", err)
	}

	// A connection that already holds the database, handed to OptimizePool as
	// it waits, is not closed by it.
	db = openDB(t, ":memory:")
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(ctx, "CREATE TABLE stock(n)"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- sqlite.OptimizePool(db) }()
	time.Sleep(100 * time.Millisecond) // OptimizePool waits for the connection
	c.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO stock VALUES (1)"); err != nil {
		t.Fatalf("after OptimizePool: %v", err)
	}
}
