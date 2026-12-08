// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"database/sql/driver"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"
)

func execArgs(t *testing.T, c *conn, sql string, args ...any) (*result, error) {
	t.Helper()
	nv := make([]driver.NamedValue, len(args))
	for i, a := range args {
		nv[i] = driver.NamedValue{Ordinal: i + 1, Value: a}
	}
	r, err := c.ExecContext(context.Background(), sql, nv)
	if err != nil {
		return nil, err
	}
	return r.(*result), nil
}

func mustExecArgs(t *testing.T, c *conn, sql string, args ...any) *result {
	t.Helper()
	r, err := execArgs(t, c, sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A write run again on its connection runs the statement it prepared the
// first time, outside a transaction and in one, with its own results.
func TestExecKeepsWrite(t *testing.T) {
	c := fileConn(t, filepath.Join(t.TempDir(), "w.db"))
	mustExec(t, c, `CREATE TABLE t(id INTEGER PRIMARY KEY, k TEXT, v)`)
	const q = `INSERT INTO t(k, v) VALUES (?, ?)`
	r := mustExecArgs(t, c, q, "a", int64(1))
	s := c.writes[q]
	if s == nil {
		t.Fatal("not kept")
	}
	if r.id != 1 || r.n != 1 {
		t.Fatalf("id %d, %d rows", r.id, r.n)
	}
	r = mustExecArgs(t, c, q, "b", int64(2))
	if c.writes[q] != s || r.id != 2 || r.n != 1 {
		t.Fatalf("prepared again, or id %d, %d rows", r.id, r.n)
	}
	mustExec(t, c, `BEGIN`)
	r = mustExecArgs(t, c, q, "c", int64(3))
	mustExec(t, c, `COMMIT`)
	if c.writes[q] != s || r.id != 3 {
		t.Fatalf("prepared again in a transaction, or id %d", r.id)
	}
	const up = `UPDATE t SET v = v + ? WHERE k <> ?`
	mustExecArgs(t, c, up, int64(10), "a")
	if r := mustExecArgs(t, c, up, int64(10), "b"); r.n != 2 {
		t.Fatalf("%d rows updated", r.n)
	}
	if got := queryOne(t, c, `SELECT group_concat(k || v, ' ') FROM t`); fmt.Sprint(got) != "[a11 b12 c23]" {
		t.Fatalf("got %v", got)
	}
	if n := s.s.Reprepares(); n != 0 {
		t.Errorf("SQLite prepared the insert again %d times", n)
	}
}

// A PRAGMA that sets something changes how SQLite prepares a write, from
// its prepare, run or not: a write kept from before would skip the foreign
// key check it turns on. The connection lets its writes go and keeps none
// any more.
func TestExecWriteCacheEndsWithChange(t *testing.T) {
	for _, run := range []bool{true, false} {
		c := fileConn(t, filepath.Join(t.TempDir(), "w.db"))
		mustExec(t, c, `CREATE TABLE p(id INTEGER PRIMARY KEY); CREATE TABLE ch(p INTEGER REFERENCES p(id))`)
		const q = `INSERT INTO ch VALUES (?)`
		mustExecArgs(t, c, q, int64(7)) // no parent: foreign keys are off
		if c.writes[q] == nil {
			t.Fatal("not kept")
		}
		if run {
			mustExec(t, c, `PRAGMA foreign_keys = ON`)
		} else {
			ds, err := c.PrepareContext(context.Background(), `PRAGMA foreign_keys = ON`)
			if err != nil {
				t.Fatal(err)
			}
			ds.Close()
		}
		if len(c.writes) != 0 {
			t.Fatalf("run %v: %d writes still kept", run, len(c.writes))
		}
		if _, err := execArgs(t, c, q, int64(8)); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
			t.Fatalf("run %v: got %v, want a foreign key error", run, err)
		}
		mustExecArgs(t, c, `INSERT INTO p VALUES (?)`, int64(9))
		if len(c.writes) != 0 {
			t.Fatalf("run %v: a write was kept on a connection that changed itself", run)
		}
	}
}

// A DSN that turns defer_foreign_keys on, which SQLite turns off at the end
// of each transaction, keeps no write.
func TestExecWriteCacheNotWithDeferredKeys(t *testing.T) {
	cn, err := (&Driver{}).Open("file:" + filepath.Join(t.TempDir(), "w.db") + "?_pragma=defer_foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer cn.Close()
	c := cn.(*conn)
	mustExec(t, c, `CREATE TABLE t(x)`)
	mustExecArgs(t, c, `INSERT INTO t VALUES (?)`, int64(1))
	if len(c.writes) != 0 {
		t.Fatal("a write was kept")
	}
}

// After a change of the schema, made on another connection, SQLite prepares
// a kept write again as it runs: the write does what the new schema says.
// It is let go then, so that the next one is prepared and sorted from
// nothing: a write whose trigger writes main is kept, and one whose trigger
// reads what only its connection has is not.
func TestExecWriteCacheFollowsSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.db")
	c := fileConn(t, path)
	mustExec(t, c, `CREATE TABLE t(x); CREATE TABLE log(x)`)
	const q = `INSERT INTO t VALUES (?)`
	mustExecArgs(t, c, q, int64(1))
	s := c.writes[q]
	if s == nil {
		t.Fatal("not kept")
	}
	other := fileConn(t, path)
	mustExec(t, other, `CREATE UNIQUE INDEX t_x ON t(x)`)
	if _, err := execArgs(t, c, q, int64(1)); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("got %v, want a UNIQUE error", err)
	}
	if c.writes[q] == s {
		t.Fatal("the write SQLite prepared again is still kept")
	}
	mustExecArgs(t, c, q, int64(2))
	s = c.writes[q]
	if s == nil {
		t.Fatal("not kept again")
	}
	mustExec(t, other, `CREATE TRIGGER t_log AFTER INSERT ON t BEGIN INSERT INTO log VALUES (new.x * 10); END`)
	mustExecArgs(t, c, q, int64(3))
	mustExecArgs(t, c, q, int64(4))
	s = c.writes[q]
	if s == nil {
		t.Fatal("a write whose trigger writes main is not kept")
	}
	mustExecArgs(t, c, q, int64(5))
	if c.writes[q] != s {
		t.Fatal("a kept write whose trigger writes main was prepared again")
	}
	if got := queryOne(t, c, `SELECT group_concat(x) FROM log`); fmt.Sprint(got) != "[30,40,50]" {
		t.Fatalf("log has %v", got)
	}
	mustExec(t, other, `DROP TRIGGER t_log; CREATE TRIGGER t_log AFTER INSERT ON t BEGIN INSERT INTO log VALUES (last_insert_rowid()); END`)
	mustExecArgs(t, c, q, int64(6))
	mustExecArgs(t, c, q, int64(7))
	if got := queryOne(t, c, `SELECT count(*) FROM log`); fmt.Sprint(got) != "[5]" {
		t.Fatalf("log has %v rows", got)
	}
	if c.writes[q] != nil {
		t.Fatal("a write whose trigger reads last_insert_rowid() is kept")
	}
}

// A kept write in a read-only transaction is refused as one prepared there:
// SQLite checks query_only as the write runs.
func TestExecWriteCacheInReadOnlyTx(t *testing.T) {
	c := fileConn(t, filepath.Join(t.TempDir(), "w.db"))
	mustExec(t, c, `CREATE TABLE t(x)`)
	const q = `INSERT INTO t VALUES (?)`
	mustExecArgs(t, c, q, int64(1))
	if c.writes[q] == nil {
		t.Fatal("not kept")
	}
	tx, err := c.BeginTx(context.Background(), driver.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := execArgs(t, c, q, int64(2)); err == nil || !strings.Contains(err.Error(), "readonly") {
		t.Fatalf("got %v, want a readonly error", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	mustExecArgs(t, c, q, int64(3))
	if got := queryOne(t, c, `SELECT group_concat(x) FROM t`); fmt.Sprint(got) != "[1,3]" {
		t.Fatalf("got %v", got)
	}
}

// A write SQLite prepares again for its arguments, as it does for a LIMIT
// or a partial index the write compares a parameter with, is not kept, and
// each run writes the rows of its own arguments.
func TestExecWriteCacheNotPreparedAgain(t *testing.T) {
	c := fileConn(t, filepath.Join(t.TempDir(), "w.db"))
	mustExec(t, c, `CREATE TABLE t(k INTEGER, j TEXT, v INTEGER, n INTEGER DEFAULT 0);
		CREATE INDEX p ON t(v) WHERE k = 5 AND j = 'x';
		INSERT INTO t(k, j, v) VALUES (5, 'x', 1), (5, 'x', 2), (5, 'y', 3), (6, 'y', 4)`)
	const lim = `UPDATE t SET n = n + 1 WHERE rowid IN (SELECT rowid FROM t ORDER BY v LIMIT ?)`
	const part = `UPDATE t SET n = n + 10 WHERE rowid IN (SELECT rowid FROM t WHERE k = ? AND j = ? ORDER BY v)`
	for _, w := range []struct {
		q    string
		args []any
		n    int64
	}{
		{lim, []any{int64(1)}, 1},
		{lim, []any{int64(3)}, 3},
		{part, []any{int64(5), "x"}, 2},
		{part, []any{int64(5), "y"}, 1},
		{part, []any{int64(5), "x"}, 2},
		{part, []any{int64(5), "y"}, 1},
	} {
		if r := mustExecArgs(t, c, w.q, w.args...); r.n != w.n {
			t.Errorf("%s with %v: %d rows, want %d", w.q, w.args, r.n, w.n)
		}
		if c.writes[w.q] != nil {
			t.Errorf("%s: kept", w.q)
		}
	}
	if got := queryOne(t, c, `SELECT group_concat(n) FROM (SELECT n FROM t ORDER BY v)`); fmt.Sprint(got) != "[22,21,21,0]" {
		t.Fatalf("got %v", got)
	}
}

// A write that fails is let go: the next one prepares from nothing.
func TestExecWriteCacheDropsFailed(t *testing.T) {
	c := fileConn(t, filepath.Join(t.TempDir(), "w.db"))
	mustExec(t, c, `CREATE TABLE t(x UNIQUE)`)
	const q = `INSERT INTO t VALUES (?)`
	mustExecArgs(t, c, q, int64(1))
	if _, err := execArgs(t, c, q, int64(1)); err == nil {
		t.Fatal("no UNIQUE error")
	}
	if c.writes[q] != nil {
		t.Fatal("the failed write is still kept")
	}
	mustExecArgs(t, c, q, int64(2))
	if got := queryOne(t, c, `SELECT group_concat(x) FROM t`); fmt.Sprint(got) != "[1,2]" {
		t.Fatalf("got %v", got)
	}
}

// Only an Exec of one statement that writes the main database is kept, and
// a kept write lets its text and BLOB arguments go once it ran.
func TestExecWriteCacheKeepsOnlyOneWrite(t *testing.T) {
	c := fileConn(t, filepath.Join(t.TempDir(), "w.db"))
	mustExec(t, c, `CREATE TABLE t(x)`)
	for _, q := range []string{
		`INSERT INTO t VALUES (1); INSERT INTO t VALUES (2)`,
		`SELECT 1`,
		`EXPLAIN INSERT INTO t VALUES (3)`,
		`CREATE TABLE u(x)`,
	} {
		mustExec(t, c, q)
		if c.writes[q] != nil {
			t.Errorf("%s: kept", q)
		}
	}
	const q = `INSERT INTO t VALUES (?)`
	mustExecArgs(t, c, q, make([]byte, 16))
	s := c.writes[q]
	if s == nil {
		t.Fatal("not kept")
	}
	before := s.s.MemUsed()
	mustExecArgs(t, c, q, make([]byte, 1<<20))
	if c.writes[q] != s {
		t.Fatal("prepared again")
	}
	if after := s.s.MemUsed(); after > before+1<<19 {
		t.Errorf("%d bytes held after the write, %d before", after, before)
	}
}

// A connection keeps at most maxWrites writes.
func TestExecWriteCacheBounded(t *testing.T) {
	c := fileConn(t, filepath.Join(t.TempDir(), "w.db"))
	mustExec(t, c, `CREATE TABLE t(x)`)
	for i := range maxWrites + 10 {
		mustExec(t, c, fmt.Sprintf(`INSERT INTO t VALUES (%d)`, i))
	}
	if len(c.writes) != maxWrites {
		t.Fatalf("%d writes kept", len(c.writes))
	}
	if got := queryOne(t, c, `SELECT count(*) FROM t`); fmt.Sprint(got) != fmt.Sprintf("[%d]", maxWrites+10) {
		t.Fatalf("got %v", got)
	}
}

// The writes a connection keeps hold at most maxKeptBytes, and a write that
// holds more than maxKeptBytes/8 is not kept.
func TestExecWriteCacheBoundedBytes(t *testing.T) {
	c := fileConn(t, filepath.Join(t.TempDir(), "w.db"))
	mustExec(t, c, `CREATE TABLE t(a, b, c)`)
	insert := func(rows int, literal bool) string {
		var b strings.Builder
		b.WriteString(`INSERT INTO t VALUES `)
		for i := range rows {
			if i > 0 {
				b.WriteString(`,`)
			}
			if literal {
				fmt.Fprintf(&b, `(%d, 'x%d', %d)`, i, i, i)
			} else {
				b.WriteString(`(?, ?, ?)`)
			}
		}
		return b.String()
	}
	big := insert(1000, true)
	mustExec(t, c, big)
	if c.writes[big] != nil {
		t.Errorf("a write of 1000 rows is kept")
	}
	for rows := 40; rows < 40+maxWrites; rows++ {
		args := make([]any, 3*rows)
		for i := range args {
			args[i] = int64(i)
		}
		mustExecArgs(t, c, insert(rows, false), args...)
	}
	sum := 0
	for _, s := range c.writes {
		if s.size > maxKeptBytes/8 {
			t.Errorf("a write of %d bytes is kept", s.size)
		}
		sum += s.size
	}
	if sum != c.writeBytes || sum > maxKeptBytes || len(c.writes) == maxWrites {
		t.Errorf("%d writes kept, %d bytes, counted %d", len(c.writes), sum, c.writeBytes)
	}
	mustExec(t, c, `PRAGMA foreign_keys = ON`)
	if len(c.writes) != 0 || c.writeBytes != 0 {
		t.Errorf("%d writes, %d bytes after a change", len(c.writes), c.writeBytes)
	}
}

// A connection a host callback broke runs no more C, and keeps no write: its
// own write can succeed before a batch it runs for others breaks it.
func TestExecWriteCacheNotOnBrokenConn(t *testing.T) {
	c := fileConn(t, filepath.Join(t.TempDir(), "w.db"))
	mustExec(t, c, `CREATE TABLE t(x)`)
	const q = `INSERT INTO t VALUES (1)`
	p, _, err := c.prepare(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	st := newStmt(c, p, q, false)
	defer st.Close()
	if _, err := st.exec(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if !c.keepsWrite(st) {
		t.Fatal("not kept on a sound connection")
	}
	c.c.BreakForTest("test: a host callback panicked")
	if c.keepsWrite(st) {
		t.Error("kept on a broken connection")
	}
}

// The caches find a statement by a copy of its SQL, so that a key cut from
// a long string of the caller's does not keep that string alive.
func TestKeptSQLIsCopied(t *testing.T) {
	c := fileConn(t, filepath.Join(t.TempDir(), "w.db"))
	mustExec(t, c, `CREATE TABLE t(x)`)
	long := strings.Repeat(" ", 1<<20) + `INSERT INTO t VALUES (?)` + `SELECT x FROM t WHERE x = ?`
	w := long[1<<20 : 1<<20+len(`INSERT INTO t VALUES (?)`)]
	q := long[1<<20+len(w):]
	mustExecArgs(t, c, w, int64(1))
	queryOne(t, c, q, int64(1))
	if c.writes[w] == nil || c.queries[q] == nil {
		t.Fatal("not kept")
	}
	for k := range c.writes {
		if unsafe.StringData(k) == unsafe.StringData(w) {
			t.Error("the write cache keeps the caller's string")
		}
	}
	for k, s := range c.queries {
		if unsafe.StringData(k) == unsafe.StringData(q) || unsafe.StringData(s.kept) == unsafe.StringData(q) {
			t.Error("the query cache keeps the caller's string")
		}
	}
}
