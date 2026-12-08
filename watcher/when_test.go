// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package watcher

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liustack/sqlite"
)

// emptyTable is a virtual table with one column and no rows.
type emptyTable struct{}

func (emptyTable) Schema() string                    { return "CREATE TABLE x(v)" }
func (emptyTable) BestIndex(*sqlite.IndexInfo) error { return nil }
func (emptyTable) Open() (sqlite.VCursor, error)     { return emptyCursor{}, nil }
func (emptyTable) Disconnect() error                 { return nil }

type emptyCursor struct{}

func (emptyCursor) Filter(int, string, []driver.Value) error { return nil }
func (emptyCursor) Next() error                              { return nil }
func (emptyCursor) EOF() bool                                { return true }
func (emptyCursor) Column(int) (driver.Value, error)         { return nil, nil }
func (emptyCursor) RowID() (int64, error)                    { return 0, nil }
func (emptyCursor) Close() error                             { return nil }

// openGo opens a database whose connections have a Go function cents, a Go
// function upper of two arguments beside SQLite's of one, a Go collation
// rev, and Go modules gomod and goeach (a table-valued function), with a
// table orders that calls cents itself: a generated column, a CHECK, an
// index on an expression and a trigger of the program.
func openGo(t *testing.T) *sql.DB {
	t.Helper()
	ident := func(args []driver.Value) (driver.Value, error) { return args[0], nil }
	db := openPath(t, filepath.Join(t.TempDir(), "g.db"),
		sqlite.WithFunction("cents", 1, ident, sqlite.Deterministic),
		sqlite.WithFunction("upper", 2, ident, sqlite.Deterministic),
		sqlite.WithCollation("rev", func(a, b string) int { return strings.Compare(b, a) }),
		sqlite.WithModule("gomod", func([]string) (sqlite.VTable, error) { return emptyTable{}, nil }),
		sqlite.WithModule("goeach", func([]string) (sqlite.VTable, error) { return emptyTable{}, nil }, sqlite.EponymousOnly))
	for _, s := range []string{
		`CREATE TABLE orders (id INTEGER PRIMARY KEY, total REAL, status TEXT, c AS (cents(total)), CHECK (cents(total) IS NOT -1))`,
		`CREATE INDEX orders_cents ON orders (cents(total))`,
		`CREATE TABLE audit (n INTEGER)`,
		`CREATE TRIGGER orders_audit AFTER UPDATE ON orders BEGIN INSERT INTO audit VALUES (cents(NEW.total)); END`,
		`CREATE VIRTUAL TABLE gov USING gomod`,
	} {
		mustExec(t, db, s)
	}
	return db
}

// The When may add nothing that another program writing the table, which
// has none of this program's functions, collations and modules, would
// lack. What the table needs of them itself, it needs without the When too.
func TestWhenAddsNothing(t *testing.T) {
	db := openGo(t)
	for _, when := range []string{
		"NEW.total > 0",
		"NEW.c > 0",                       // the generated column calls cents
		"upper(NEW.status) = 'X'",         // SQLite's upper, beside the program's of two arguments
		"NEW.status = 'x' COLLATE NOCASE", // SQLite's collation
		"EXISTS (SELECT 1 FROM json_each('[1]'))",
		"cents(NEW.total) > 0 OR 1", // cents is called anyway, by the table
	} {
		if _, err := New(t.Context(), db, "orders", On(Insert, Update), When(when)); err != nil {
			t.Errorf("When(%q): %v", when, err)
		}
	}
	for _, when := range []string{
		"upper(NEW.status, 1) = 'X'",       // the program's upper
		"NEW.status = 'x' COLLATE rev",     // the program's collation
		"EXISTS (SELECT 1 FROM gov)",       // a table of the program's module
		"EXISTS (SELECT 1 FROM goeach)",    // the program's table-valued function
		"(SELECT max(v) FROM gov) IS NULL", // again, in another place
	} {
		_, err := New(t.Context(), db, "orders", On(Insert, Update), When(when))
		if err == nil || !strings.Contains(err.Error(), "another program") {
			t.Errorf("When(%q): %v, want an error that says another program would lack it", when, err)
		}
	}
	mustExec(t, db, `INSERT INTO orders (id, total) VALUES (1, 5)`)
}

// A migration of a table whose own SQL calls a Go function: Run makes the
// triggers again, and tells OnError that changes may be lost.
func TestMigrationGoFunction(t *testing.T) {
	db := openGo(t)
	w := newWatcher(t, db, "orders", When("1"))
	r := start(t, w, nil)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		`CREATE TABLE orders_new (id INTEGER PRIMARY KEY, total REAL, status TEXT, c AS (cents(total)))`,
		`INSERT INTO orders_new (id, total, status) SELECT id, total, status FROM orders`,
		`DROP TABLE orders`,
		`ALTER TABLE orders_new RENAME TO orders`,
		`CREATE TRIGGER orders_audit AFTER UPDATE ON orders BEGIN INSERT INTO audit VALUES (cents(NEW.total)); END`,
	} {
		mustExec(t, tx, s)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	r.waitErr(t, ErrChangesLost)
	mustExec(t, db, `INSERT INTO orders (id, total) VALUES (1, 5)`)
	r.wait(t, 1)
	for _, err := range r.errors() {
		if !errors.Is(err, ErrChangesLost) {
			t.Errorf("OnError got %v", err)
		}
	}
}

// sqliteModules are the modules of a connection with no module of the
// program, but those of PRAGMAs, which SQLite makes as they are used.
func TestSQLiteModules(t *testing.T) {
	db, _ := openDB(t)
	mustExec(t, db, `SELECT * FROM json_each('[]'), json_tree('[]')`) // listed once used
	rows, err := db.Query(`SELECT name FROM pragma_module_list WHERE name NOT LIKE 'pragma\_%' ESCAPE '\' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var have []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		have = append(have, n)
	}
	if strings.Join(have, " ") != strings.Join(sqliteModules, " ") {
		t.Fatalf("the modules of SQLite are %v, the package has %v", have, sqliteModules)
	}
}
