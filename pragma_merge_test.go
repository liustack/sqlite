// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"database/sql"
	"testing"
)

// The tests of this file check how goClassify (engine/os.c) sorts PRAGMAs
// and the tables of SQLite's pragma module (pragma_data_version and the
// like): which statements merge, and which make a connection leave group
// commit.

// sorted prepares q on c without running it, and gives what goClassify
// made of it.
func sorted(t *testing.T, c *sql.Conn, q string) (mergeable, private, writes bool) {
	t.Helper()
	if err := c.Raw(func(dc any) error {
		s, _, err := dc.(*conn).c.Prepare(q)
		if err != nil {
			return err
		}
		defer s.Finalize()
		mergeable, private, writes = s.Mergeable(), s.Private(), !s.ReadOnly()
		return nil
	}); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return
}

// dataVersion is PRAGMA data_version on c.
func dataVersion(t *testing.T, c *sql.Conn) int {
	t.Helper()
	var v int
	if err := c.QueryRowContext(context.Background(), `PRAGMA data_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// apart makes the data_version of caller differ from the one of holder:
// caller sees the commits of other one by one, holder sees them at once.
func apart(t *testing.T, holder, caller, other *sql.Conn) {
	t.Helper()
	for range 10 {
		mExec(t, other, `INSERT INTO h VALUES (0)`)
		var n int
		if err := caller.QueryRowContext(context.Background(), `SELECT count(*) FROM h`).Scan(&n); err != nil {
			t.Fatal(err)
		}
	}
	if dataVersion(t, holder) == dataVersion(t, caller) {
		t.Fatal("the holder and the caller have the same data_version")
	}
}

// threeConns gives three connections of db.
func threeConns(t *testing.T, db *sql.DB) (a, b, c *sql.Conn) {
	t.Helper()
	var cs [3]*sql.Conn
	for i := range cs {
		var err error
		if cs[i], err = db.Conn(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cs[i].Close() })
	}
	return cs[0], cs[1], cs[2]
}

// A read of a table of SQLite's pragma module runs a PRAGMA on the
// connection that steps the statement, and data_version is of that
// connection. A write that reads such a table never merges, in every form
// the authorizer sees, and stores the value of its caller's connection.
func TestPragmaTableNotMerged(t *testing.T) {
	db := mOpen(t, "file:"+mPath(t)+"?_pragma=journal_mode(WAL)")
	mExec(t, db, schemaH)
	mExec(t, db, `CREATE TABLE t(v)`)
	mExec(t, db, `CREATE TABLE d(data_version)`)
	mExec(t, db, `CREATE VIEW v AS SELECT data_version FROM pragma_data_version`)
	mExec(t, db, `CREATE TABLE g(x)`)
	mExec(t, db, `CREATE TRIGGER gt BEFORE INSERT ON g WHEN (SELECT data_version FROM pragma_data_version) < 0 BEGIN SELECT RAISE(ABORT, 'no'); END`)
	// A table of the program whose name starts as the pragma module's
	// does not merge either: the name is what goClassify looks at.
	mExec(t, db, `CREATE TABLE pragma_mine(v)`)
	holder, caller, other := threeConns(t, db)
	const q = `INSERT INTO t SELECT data_version FROM pragma_data_version`
	for _, s := range []string{
		q,
		`INSERT INTO t SELECT count(*) FROM pragma_data_version`,
		`INSERT INTO t SELECT name FROM pragma_table_list WHERE name = 't'`,
		`INSERT INTO t SELECT (SELECT data_version FROM main.pragma_data_version)`,
		`INSERT INTO t SELECT 1 FROM d WHERE data_version IN pragma_data_version`,
		`INSERT INTO t SELECT * FROM PRAGMA_DATA_VERSION`,
		`INSERT INTO t SELECT * FROM v`,
		`INSERT INTO g VALUES (1)`,
		`INSERT INTO t SELECT v FROM pragma_mine`,
	} {
		if m, p, _ := sorted(t, caller, s); m || !p {
			t.Errorf("%s: mergeable %v, private %v", s, m, p)
		}
	}
	if m, _, _ := sorted(t, caller, `INSERT INTO t SELECT x FROM g`); !m {
		t.Error("a write that reads a table of the program does not merge")
	}

	apart(t, holder, caller, other)
	if err := behind(t, holder, func() error {
		_, err := caller.ExecContext(context.Background(), q)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var stored int
	if err := db.QueryRow(`SELECT v FROM t`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if want := dataVersion(t, caller); stored != want {
		t.Fatalf("stored data_version %d, the caller's is %d (the holder's %d)", stored, want, dataVersion(t, holder))
	}
}

// A write that merged once, kept by the connection that ran it for others,
// reads a pragma table after a change of the schema. SQLite prepares it
// again as the batch steps it, goClassify refuses it there, and it runs on
// its caller's connection.
func TestPragmaTableAfterSchemaChange(t *testing.T) {
	db := mOpen(t, "file:"+mPath(t)+"?_pragma=journal_mode(WAL)")
	mExec(t, db, schemaH)
	mExec(t, db, `CREATE TABLE t(v)`)
	mExec(t, db, `CREATE VIEW v AS SELECT -1 AS x`)
	holder, caller, other := threeConns(t, db)
	const q = `INSERT INTO t SELECT x FROM v`
	ctx := context.Background()
	var before, after int
	if err := holder.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := behind(t, holder, func() error {
		_, err := caller.ExecContext(ctx, q)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := holder.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after-before != 2 {
		t.Fatalf("the first insert did not merge (total_changes went from %d to %d)", before, after)
	}
	mExec(t, other, `DROP VIEW v`)
	mExec(t, other, `CREATE VIEW v AS SELECT data_version AS x FROM pragma_data_version`)
	apart(t, holder, caller, other)
	if err := behind(t, holder, func() error {
		_, err := caller.ExecContext(ctx, q)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var stored int
	if err := db.QueryRow(`SELECT v FROM t WHERE v >= 0`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if want := dataVersion(t, caller); stored != want {
		t.Fatalf("stored data_version %d, the caller's is %d (the holder's %d)", stored, want, dataVersion(t, holder))
	}
}

// PRAGMA optimize as a table, pragma_optimize, runs ANALYZE inside a
// statement SQLite counts as a read. It must wait for the write lock as
// PRAGMA optimize does (TestOptimizeWaitsForWriteLock), and never merge.
func TestOptimizeTableWaitsForWriteLock(t *testing.T) {
	for _, mode := range []string{"wal", "delete"} {
		t.Run(mode, func(t *testing.T) {
			db := mOpen(t, "file:"+mPath(t)+"?_pragma=journal_mode("+mode+")")
			mExec(t, db, schemaH)
			mExec(t, db, `CREATE TABLE t(x)`)
			mExec(t, db, `CREATE INDEX tx ON t(x)`)
			mExec(t, db, `INSERT INTO t VALUES (1), (2), (3)`)
			ctx := context.Background()
			holder, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Close()
			for _, q := range []string{
				`SELECT * FROM pragma_optimize`,
				`SELECT * FROM pragma_optimize(0x10002)`,
				`SELECT * FROM temp.pragma_optimize`,
				`SELECT * FROM main.pragma_optimize(0x10002)`,
				`INSERT INTO h SELECT 1 FROM pragma_optimize(0x10002)`,
			} {
				if m, p, w := sorted(t, holder, q); m || !p || !w {
					t.Errorf("%s: mergeable %v, private %v, writes %v", q, m, p, w)
				}
			}
			if err := behind(t, holder, func() error {
				rows, err := db.Query(`SELECT * FROM pragma_optimize(0x10002)`)
				if err != nil {
					return err
				}
				for rows.Next() {
				}
				rows.Close()
				return rows.Err()
			}); err != nil {
				t.Fatal(err)
			}
			if n := mCount(t, db, `SELECT count(*) FROM sqlite_stat1 WHERE tbl = 't'`); n != 1 {
				t.Fatalf("sqlite_stat1 has %d rows for t, want 1", n)
			}
		})
	}
}
