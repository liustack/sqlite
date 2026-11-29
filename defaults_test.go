// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/liustack/sqlite"
)

func filePath(t *testing.T, name string) string {
	t.Helper()
	return filepath.ToSlash(filepath.Join(t.TempDir(), name))
}

func journalMode(t *testing.T, db *sql.DB) string {
	t.Helper()
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	return mode
}

// A database opened with nothing but its name is in WAL mode. A DSN that
// names a journal mode gets that one.
func TestDefaultJournalMode(t *testing.T) {
	for _, c := range []struct{ query, want string }{
		{"", "wal"},
		{"?_pragma=journal_mode(delete)", "delete"},
		{"?_pragma=main.journal_mode(truncate)", "truncate"},
		{"?_pragma=JOURNAL_MODE(wal)", "wal"},
		{"?_pragma=synchronous(normal)", "wal"},
	} {
		db := openDB(t, "file:"+filePath(t, "j.db")+c.query)
		if _, err := db.Exec("CREATE TABLE t(a)"); err != nil {
			t.Fatal(err)
		}
		if got := journalMode(t, db); got != c.want {
			t.Errorf("%q: journal_mode is %s, want %s", c.query, got, c.want)
		}
	}
	// A bare file name, not a URI.
	db := openDB(t, filePath(t, "bare.db"))
	if got := journalMode(t, db); got != "wal" {
		t.Errorf("a bare file name: journal_mode is %s, want wal", got)
	}
}

// buy reads and then writes in one transaction.
func buy(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow("SELECT n FROM stock").Scan(&n); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE stock SET n = ?", n+1); err != nil {
		return err
	}
	return tx.Commit()
}

// With nothing but the name of the file, transactions that read and then
// write wait their turn: none fails and none is lost.
func TestDefaultTransactionsWaitTheirTurn(t *testing.T) {
	db := openDB(t, filePath(t, "t.db"))
	if _, err := db.Exec("CREATE TABLE stock(n); INSERT INTO stock VALUES (0)"); err != nil {
		t.Fatal(err)
	}
	const goroutines, each = 32, 20
	var wg sync.WaitGroup
	errs := make(chan error, goroutines*each)
	for range goroutines {
		wg.Go(func() {
			for range each {
				if err := buy(db); err != nil {
					errs <- err
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("a transaction that read and then wrote: %v", err)
	}
	var n int
	if err := db.QueryRow("SELECT n FROM stock").Scan(&n); err != nil || n != goroutines*each {
		t.Fatalf("stock is %d, %v: want %d", n, err, goroutines*each)
	}
}

// _txlock=deferred starts a transaction as SQLite does: one that read
// before another connection committed cannot write.
func TestTxlockDeferredStaysDeferred(t *testing.T) {
	db := openDB(t, "file:"+filePath(t, "d.db")+"?_txlock=deferred")
	if _, err := db.Exec("CREATE TABLE stock(n); INSERT INTO stock VALUES (0)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow("SELECT n FROM stock").Scan(&n); err != nil {
		t.Fatal(err)
	}
	// It holds no write lock: another connection commits.
	if _, err := db.Exec("UPDATE stock SET n = 7"); err != nil {
		t.Fatalf("a write beside a deferred transaction that only read: %v", err)
	}
	_, err = tx.Exec("UPDATE stock SET n = ?", n+1)
	var e *sqlite.Error
	if !errors.As(err, &e) || e.Code() != sqlite.BUSY {
		t.Fatalf("a write from an old snapshot: %v, want SQLITE_BUSY", err)
	}
}

// A read-only transaction takes no write lock, and waits for no writer.
func TestDefaultReadOnlyTxBesideAWriter(t *testing.T) {
	db := openDB(t, filePath(t, "r.db"))
	if _, err := db.Exec("CREATE TABLE stock(n); INSERT INTO stock VALUES (3)"); err != nil {
		t.Fatal(err)
	}
	w, err := db.Begin() // holds the write lock
	if err != nil {
		t.Fatal(err)
	}
	defer w.Rollback()
	if _, err := w.Exec("UPDATE stock SET n = 4"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for range 2 { // two at once: neither holds what the other needs
		r, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatalf("a read-only transaction beside a writer: %v", err)
		}
		defer r.Rollback()
		var n int
		if err := r.QueryRowContext(ctx, "SELECT n FROM stock").Scan(&n); err != nil || n != 3 {
			t.Fatalf("read %d, %v: want 3, what was committed", n, err)
		}
	}
}

// A connection SQLite opened read-only opens, reads and begins as before:
// the driver's settings ask it for nothing it cannot do, and its
// transactions wait for no writer.
func TestDefaultsOnAReadOnlyDatabase(t *testing.T) {
	path := filePath(t, "ro.db")
	setup := openDB(t, "file:"+path+"?_pragma=journal_mode(delete)")
	if _, err := setup.Exec("CREATE TABLE stock(n); INSERT INTO stock VALUES (3)"); err != nil {
		t.Fatal(err)
	}
	setup.Close()
	locked := filePath(t, "0444.db")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(locked, b, 0o444); err != nil {
		t.Fatal(err)
	}
	for _, dsn := range []string{
		"file:" + path + "?mode=ro",
		"file:" + path + "?immutable=1",
		"file:" + locked,
	} {
		db := openDB(t, dsn)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		// Two transactions at once: with a write lock each, the second
		// would wait for the first.
		var txs []*sql.Tx
		for range 2 {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("%s: Begin: %v", dsn, err)
			}
			var n int
			if err := tx.QueryRow("SELECT n FROM stock").Scan(&n); err != nil || n != 3 {
				t.Fatalf("%s: read %d, %v", dsn, n, err)
			}
			txs = append(txs, tx)
		}
		for _, tx := range txs {
			if err := tx.Commit(); err != nil {
				t.Fatalf("%s: Commit: %v", dsn, err)
			}
		}
		if got := journalMode(t, db); got != "delete" {
			t.Errorf("%s: journal_mode is %s: a read-only connection changed the file", dsn, got)
		}
		cancel()
		db.Close()
	}
}

// A database without a file keeps its own journal mode, and transactions
// work as before.
func TestDefaultsWithoutAFile(t *testing.T) {
	for _, c := range []struct{ dsn, mode string }{
		{":memory:", "memory"},
		{"", "delete"},
		{"file:/defaults-memdb?vfs=memdb", "memory"},
	} {
		db := openDB(t, c.dsn)
		db.SetMaxOpenConns(1)
		if _, err := db.Exec("CREATE TABLE stock(n); INSERT INTO stock VALUES (0)"); err != nil {
			t.Fatalf("%q: %v", c.dsn, err)
		}
		if err := buy(db); err != nil {
			t.Fatalf("%q: %v", c.dsn, err)
		}
		if got := journalMode(t, db); got != c.mode {
			t.Errorf("%q: journal_mode is %s, want %s", c.dsn, got, c.mode)
		}
	}
}
