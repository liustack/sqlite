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
	"strings"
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
// the authorizer sees and in JOIN ... USING or NATURAL JOIN, which it does
// not (go_pragma_tables), and stores the value of its caller's connection.
func TestPragmaTableNotMerged(t *testing.T) {
	db := mOpen(t, "file:"+mPath(t)+"?_pragma=journal_mode(WAL)")
	mExec(t, db, schemaH)
	mExec(t, db, `CREATE TABLE t(v)`)
	mExec(t, db, `CREATE TABLE d(data_version)`)
	mExec(t, db, `CREATE VIEW v AS SELECT data_version FROM pragma_data_version`)
	mExec(t, db, `CREATE TABLE g(x)`)
	mExec(t, db, `CREATE TRIGGER gt BEFORE INSERT ON g WHEN (SELECT data_version FROM pragma_data_version) < 0 BEGIN SELECT RAISE(ABORT, 'no'); END`)
	mExec(t, db, `CREATE TABLE g2(x)`)
	mExec(t, db, `CREATE TRIGGER g2t AFTER INSERT ON g2 BEGIN INSERT INTO t SELECT 1 FROM d JOIN pragma_data_version USING (data_version); END`)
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
		`INSERT INTO t SELECT 1 FROM d NATURAL JOIN pragma_data_version`,
		`INSERT INTO t SELECT 1 FROM d JOIN pragma_data_version USING (data_version)`,
		`INSERT INTO g2 VALUES (1)`,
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
// PRAGMA optimize does (TestOptimizeWaitsForWriteLock), and never merge. That
// holds also for one named only in JOIN ... USING or NATURAL JOIN, of whose
// columns SQLite tells the authorizer nothing.
func TestOptimizeTableWaitsForWriteLock(t *testing.T) {
	// open gives a database whose table t has no statistics, so that
	// PRAGMA optimize writes them, and a connection of it.
	open := func(t *testing.T, mode string) (*sql.DB, *sql.Conn) {
		db := mOpen(t, "file:"+mPath(t)+"?_pragma=journal_mode("+mode+")")
		mExec(t, db, schemaH)
		mExec(t, db, `CREATE TABLE t(x)`)
		mExec(t, db, `CREATE INDEX tx ON t(x)`)
		mExec(t, db, `CREATE TABLE u(optimize)`)
		mExec(t, db, `INSERT INTO u VALUES (NULL)`)
		mExec(t, db, `INSERT INTO t VALUES (1), (2), (3)`)
		holder, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { holder.Close() })
		return db, holder
	}
	for _, mode := range []string{"wal", "delete"} {
		t.Run(mode, func(t *testing.T) {
			_, holder := open(t, mode)
			for _, q := range []string{
				`SELECT * FROM pragma_optimize`,
				`SELECT * FROM pragma_optimize(0x10002)`,
				`SELECT * FROM temp.pragma_optimize`,
				`SELECT * FROM main.pragma_optimize(0x10002)`,
				`INSERT INTO h SELECT 1 FROM pragma_optimize(0x10002)`,
				`SELECT 1 FROM u JOIN pragma_optimize(0x10002) USING (optimize)`,
				`SELECT * FROM u NATURAL JOIN pragma_optimize(0x10002)`,
				`INSERT INTO h SELECT 1 FROM u NATURAL JOIN pragma_optimize(0x10002)`,
			} {
				if m, p, w := sorted(t, holder, q); m || !p || !w {
					t.Errorf("%s: mergeable %v, private %v, writes %v", q, m, p, w)
				}
			}
			for _, q := range []string{
				`SELECT * FROM pragma_optimize(0x10002)`,
				`SELECT * FROM u NATURAL JOIN pragma_optimize(0x10002)`,
			} {
				db, holder := open(t, mode)
				if err := behind(t, holder, func() error {
					rows, err := db.Query(q)
					if err != nil {
						return err
					}
					for rows.Next() {
					}
					rows.Close()
					return rows.Err()
				}); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
				if n := mCount(t, db, `SELECT count(*) FROM sqlite_stat1 WHERE tbl = 't'`); n != 1 {
					t.Fatalf("%s: sqlite_stat1 has %d rows for t, want 1", q, n)
				}
			}
		})
	}
}

// A PRAGMA with an argument makes the connection leave group commit for
// good (ChangedItself), except the ones that only read, optimize, and
// wal_checkpoint and table_list on the main database. Without an argument
// a PRAGMA reads, and the connection keeps merging.
func TestPragmaChangesConn(t *testing.T) {
	cases := []struct {
		q       string
		changes bool
	}{
		{`PRAGMA wal_checkpoint`, false},
		{`PRAGMA incremental_vacuum`, false},
		{`PRAGMA table_list`, false},
		{`PRAGMA user_version`, false},
		{`PRAGMA application_id`, false},
		{`PRAGMA data_version`, false},
		{`PRAGMA freelist_count`, false},
		{`PRAGMA page_count`, false},
		{`PRAGMA shrink_memory`, false},
		{`PRAGMA journal_mode`, false},
		{`PRAGMA optimize`, false},
		{`PRAGMA foreign_keys`, false},
		{`PRAGMA synchronous`, false},
		{`PRAGMA busy_timeout`, false},
		{`PRAGMA cache_size`, false},
		{`PRAGMA wal_autocheckpoint`, false},
		{`PRAGMA nosuch`, false},

		{`PRAGMA table_info(t)`, false},
		{`PRAGMA table_xinfo(t)`, false},
		{`PRAGMA index_info(tx)`, false},
		{`PRAGMA index_xinfo(tx)`, false},
		{`PRAGMA index_list(t)`, false},
		{`PRAGMA foreign_key_list(t)`, false},
		{`PRAGMA foreign_key_check(t)`, false},
		{`PRAGMA integrity_check(5)`, false},
		{`PRAGMA quick_check(t)`, false},
		{`PRAGMA optimize=0x10002`, false},
		{`PRAGMA wal_checkpoint(TRUNCATE)`, false},
		{`PRAGMA wal_checkpoint(PASSIVE)`, false},
		{`PRAGMA main.wal_checkpoint(FULL)`, false},
		{`PRAGMA wal_checkpoint=RESTART`, false},
		{`PRAGMA table_list(t)`, false},
		{`PRAGMA main.table_list(t)`, false},

		// Another schema: temp opens the temp database of the connection.
		{`PRAGMA temp.wal_checkpoint(TRUNCATE)`, true},
		{`PRAGMA temp.table_list(t)`, true},

		{`PRAGMA incremental_vacuum(1)`, true},
		{`PRAGMA user_version=7`, true},
		{`PRAGMA application_id=7`, true},
		{`PRAGMA data_version=1`, true},
		{`PRAGMA freelist_count=1`, true},
		{`PRAGMA page_count=1`, true},
		{`PRAGMA shrink_memory=1`, true},
		{`PRAGMA journal_mode=WAL`, true},
		{`PRAGMA journal_mode=w`, true},
		{`PRAGMA journal_mode=truncate`, true},
		{`PRAGMA journal_mode=delete`, true},
		{`PRAGMA journal_mode=nosuch`, true},
		{`PRAGMA wal_autocheckpoint=100`, true},
		{`PRAGMA foreign_keys=OFF`, true},
		{`PRAGMA defer_foreign_keys=ON`, true},
		{`PRAGMA recursive_triggers=ON`, true},
		{`PRAGMA case_sensitive_like=ON`, true},
		{`PRAGMA synchronous=OFF`, true},
		{`PRAGMA busy_timeout=100`, true},
		{`PRAGMA cache_size=100`, true},
		{`PRAGMA locking_mode=NORMAL`, true},
		{`PRAGMA query_only=ON`, true},
		{`PRAGMA secure_delete=ON`, true},
		{`PRAGMA mmap_size=0`, true},
		{`PRAGMA temp_store=MEMORY`, true},
		{`PRAGMA max_page_count=100000`, true},
		{`PRAGMA analysis_limit=10`, true},
		{`PRAGMA nosuch=1`, true},
	}
	for _, tc := range cases {
		c := fileConn(t, mPath(t))
		mustExec(t, c, `CREATE TABLE t(x); CREATE INDEX tx ON t(x)`)
		if c.c.ChangedItself() {
			t.Fatal("a new connection changed itself")
		}
		if _, err := c.ExecContext(context.Background(), tc.q, nil); err != nil {
			t.Errorf("%s: %v", tc.q, err)
		}
		if got := c.c.ChangedItself(); got != tc.changes {
			t.Errorf("%s: changed itself %v, want %v", tc.q, got, tc.changes)
		}
	}
}

// A connection that ran one of these PRAGMAs still runs the writes of
// others, or no longer does.
func TestMergeAfterPragma(t *testing.T) {
	cases := []struct {
		q      string
		merges bool
	}{
		{`PRAGMA wal_checkpoint`, true},
		{`PRAGMA wal_checkpoint(TRUNCATE)`, true},
		{`PRAGMA main.wal_checkpoint(TRUNCATE)`, true},
		{`PRAGMA table_list(t)`, true},
		{`PRAGMA temp.wal_checkpoint(TRUNCATE)`, false},
		{`PRAGMA user_version=3`, false},
		{`PRAGMA journal_mode=WAL`, false},
		{`PRAGMA cache_size=100`, false},
	}
	for _, tc := range cases {
		t.Run(tc.q, func(t *testing.T) {
			db := mOpen(t, "file:"+mPath(t)+"?_pragma=journal_mode(WAL)")
			mExec(t, db, schemaH)
			mExec(t, db, `CREATE TABLE t(x)`)
			ctx := context.Background()
			holder, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Close()
			mExec(t, holder, tc.q)
			var before, after int
			if err := holder.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&before); err != nil {
				t.Fatal(err)
			}
			if err := behind(t, holder, func() error {
				_, err := db.Exec(`INSERT INTO t VALUES (1)`)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := holder.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&after); err != nil {
				t.Fatal(err)
			}
			// The holder's own row is 1. A merged insert ran on it too.
			if got := after-before == 2; got != tc.merges {
				t.Fatalf("the holder ran the insert of another caller: %v, want %v", got, tc.merges)
			}
		})
	}
}

// The statements a connection keeps for queries and writes stay after
// wal_checkpoint or table_list, and go after a PRAGMA that changes it.
func TestPragmaKeepsCaches(t *testing.T) {
	cases := []struct {
		q     string
		keeps bool
	}{
		{`PRAGMA wal_checkpoint(TRUNCATE)`, true},
		{`PRAGMA main.wal_checkpoint(PASSIVE)`, true},
		{`PRAGMA table_list(t)`, true},
		{`PRAGMA temp.table_list(t)`, false},
		{`PRAGMA user_version=3`, false},
		{`PRAGMA cache_size=100`, false},
	}
	const read, write = `SELECT count(*) FROM t`, `INSERT INTO t VALUES (1)`
	for _, tc := range cases {
		c := fileConn(t, mPath(t))
		mustExec(t, c, `CREATE TABLE t(x)`)
		queryOne(t, c, read)
		mustExec(t, c, write)
		if c.queries[read] == nil || c.writes[write] == nil {
			t.Fatal("the query or the write was not kept")
		}
		mustExec(t, c, tc.q)
		q, w := c.queries[read] != nil, c.writes[write] != nil
		if q != tc.keeps || w != tc.keeps {
			t.Errorf("%s: query kept %v, write kept %v, want %v", tc.q, q, w, tc.keeps)
		}
	}
}

// After wal_checkpoint or table_list with an argument, the connection has
// the settings of a connection just opened, as the driver reads them and
// as SQLite gives them.
func TestPragmaLeavesSettings(t *testing.T) {
	settings := func(c *conn) string {
		t.Helper()
		var b strings.Builder
		for _, p := range []string{
			"analysis_limit", "automatic_index", "busy_timeout", "cache_size", "cache_spill",
			"cell_size_check", "defer_foreign_keys", "foreign_keys", "full_column_names",
			"ignore_check_constraints", "journal_mode", "journal_size_limit", "legacy_alter_table",
			"locking_mode", "max_page_count", "mmap_size", "query_only", "recursive_triggers",
			"reverse_unordered_selects", "secure_delete", "short_column_names", "synchronous",
			"temp_store", "threads", "trusted_schema", "wal_autocheckpoint", "writable_schema",
		} {
			fmt.Fprintf(&b, "%s=%v ", p, queryOne(t, c, "PRAGMA "+p))
		}
		fmt.Fprintf(&b, "databases=%v ", queryOne(t, c, "SELECT name FROM pragma_database_list"))
		fmt.Fprintf(&b, "driver: busy %v, checkpoint every %d, by SQLite %v", c.busyTimeout, c.walEvery, c.walSQLite)
		return b.String()
	}
	for _, q := range []string{
		`PRAGMA wal_checkpoint(TRUNCATE)`,
		`PRAGMA main.wal_checkpoint(RESTART)`,
		`PRAGMA table_list(t)`,
		`PRAGMA main.table_list(t)`,
	} {
		p := mPath(t)
		c := fileConn(t, p)
		mustExec(t, c, `CREATE TABLE t(x)`)
		mustExec(t, c, `INSERT INTO t VALUES (1)`)
		mustExec(t, c, q)
		if got, want := settings(c), settings(fileConn(t, p)); got != want {
			t.Errorf("after %s:\n%s\na new connection:\n%s", q, got, want)
		}
	}
}
