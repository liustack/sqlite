// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strconv"
	"testing"
)

// A statement that fails part way, merged, keeps what it would keep alone:
// SQLite's rule (sqlite3VdbeHalt), not a guess from the error code. Alone,
// its autocommit transaction commits the rows before the failure only for
// ON CONFLICT FAIL, and rolls back the rest. Inside the batch's transaction
// SQLite undoes a failed statement only when it opened a statement journal
// for it, which it does not for a write it takes to fail before it writes:
// a STRICT type check, or a virtual table that wrote its shadow tables.

// halfCase is a statement that fails after it wrote, with its schema and a
// query that shows what it left. integrity names an FTS5 table to check.
type halfCase struct {
	name, schema, stmt, check, integrity string
}

var halfCases = []halfCase{
	// STRICT: OP_TypeCheck fails with SQLITE_CONSTRAINT_DATATYPE under
	// OE_Abort, and nothing asks for a statement journal.
	{name: "strict insert", schema: `CREATE TABLE s(a INT, b INT) STRICT`,
		stmt: `INSERT INTO s VALUES (1, 10), (2, 'bad')`, check: `SELECT group_concat(a || ':' || b) FROM s`},
	{name: "strict insert or fail", schema: `CREATE TABLE s(a INT, b INT) STRICT`,
		stmt: `INSERT OR FAIL INTO s VALUES (1, 10), (2, 'bad')`, check: `SELECT group_concat(a || ':' || b) FROM s`},
	{name: "strict insert or replace", schema: `CREATE TABLE s(id INT UNIQUE, v INT) STRICT; INSERT INTO s VALUES (1, 100)`,
		stmt: `INSERT OR REPLACE INTO s VALUES (1, 200), (2, 'bad')`, check: `SELECT group_concat(id || ':' || v) FROM s`},
	{name: "strict upsert", schema: `CREATE TABLE s(id INT UNIQUE, v INT) STRICT; INSERT INTO s VALUES (1, 100)`,
		stmt:  `INSERT INTO s VALUES (1, 200), (2, 'bad') ON CONFLICT(id) DO UPDATE SET v = excluded.v`,
		check: `SELECT group_concat(id || ':' || v) FROM s`},
	{name: "strict insert select", schema: `CREATE TABLE src(a, b); INSERT INTO src VALUES (1, 10), (2, 'bad'); CREATE TABLE s(a INT, b INT) STRICT`,
		stmt: `INSERT INTO s SELECT a, b FROM src`, check: `SELECT group_concat(a || ':' || b) FROM s`},
	{name: "strict generated column", schema: `CREATE TABLE s(a INT, g INT GENERATED ALWAYS AS (CASE a WHEN 1 THEN 10 ELSE 'bad' END) STORED) STRICT`,
		stmt: `INSERT INTO s(a) VALUES (1), (2)`, check: `SELECT group_concat(a || ':' || g) FROM s`},
	{name: "strict update", schema: `CREATE TABLE s(a INT, b INT) STRICT; INSERT INTO s VALUES (1, 10), (2, 20)`,
		stmt: `UPDATE s SET b = CASE a WHEN 1 THEN 99 ELSE 'bad' END`, check: `SELECT group_concat(a || ':' || b) FROM s`},
	// Alone, the type error rolls back before the deferred key is checked.
	{name: "strict deferred foreign key",
		schema: `CREATE TABLE p(id INT PRIMARY KEY); CREATE TABLE s(a INT, b INT, pid INT REFERENCES p(id) DEFERRABLE INITIALLY DEFERRED) STRICT`,
		stmt:   `INSERT INTO s VALUES (1, 10, 999), (2, 'bad', NULL)`, check: `SELECT group_concat(a || ':' || b) FROM s`},
	// A virtual table writes one row in its shadow tables, then a trigger
	// on another stops it with RAISE(ABORT): one row, so no journal.
	{name: "fts5 insert", schema: `CREATE VIRTUAL TABLE ft USING fts5(b); INSERT INTO ft VALUES ('seed');
		CREATE TRIGGER tr AFTER INSERT ON ft_docsize BEGIN SELECT RAISE(ABORT, 'stop docsize'); END`,
		stmt: `INSERT INTO ft VALUES ('half written')`, check: `SELECT group_concat(c0, '|') FROM ft_content`, integrity: "ft"},
	{name: "fts5 update", schema: `CREATE VIRTUAL TABLE ft USING fts5(b); INSERT INTO ft(rowid, b) VALUES (1, 'keep me');
		CREATE TRIGGER tr BEFORE INSERT ON ft_content BEGIN SELECT RAISE(ABORT, 'stop content'); END`,
		stmt: `UPDATE ft SET b = 'new text' WHERE rowid = 1`, check: `SELECT group_concat(id || ':' || c0, '|') FROM ft_content`, integrity: "ft"},
	{name: "rtree insert", schema: `CREATE VIRTUAL TABLE rt USING rtree(id, lo, hi, +aux);
		CREATE TRIGGER tr AFTER UPDATE ON rt_rowid BEGIN SELECT RAISE(ABORT, 'stop aux'); END`,
		stmt: `INSERT INTO rt VALUES (1, 0, 10, 'hello')`, check: `SELECT count(*) || ' ' || coalesce(group_concat(id || ':' || aux), '') FROM rt`},
	// OR FAIL keeps row 2, and writing its terms fails: alone that is the
	// commit failing, which gives its own error and rolls back.
	{name: "fts5 or fail then index fails", schema: `CREATE VIRTUAL TABLE ft USING fts5(b);
		INSERT INTO ft(ft, rank) VALUES ('automerge', 0); INSERT INTO ft(ft, rank) VALUES ('crisismerge', 2);
		INSERT INTO ft(rowid, b) VALUES (1, 'seed words here');
		UPDATE ft_data SET block = x'ffffffff' || substr(block, 5) WHERE id NOT IN (1, 10)`,
		stmt: `INSERT OR FAIL INTO ft(rowid, b) VALUES (2, 'new words'), (1, 'dup')`, check: `SELECT group_concat(id || ':' || c0, '|') FROM ft_content`},
	// What SQLite keeps stays kept.
	{name: "or fail unique", schema: `CREATE TABLE u(x UNIQUE); INSERT INTO u VALUES (2)`,
		stmt: `INSERT OR FAIL INTO u VALUES (1), (2), (3)`, check: `SELECT group_concat(x) FROM u`},
	{name: "raise fail", schema: `CREATE TABLE t(x); CREATE TRIGGER tr AFTER INSERT ON t WHEN new.x = 2 BEGIN SELECT RAISE(FAIL, 'two'); END`,
		stmt: `INSERT INTO t VALUES (1), (2), (3)`, check: `SELECT group_concat(x) FROM t`},
	{name: "fts5 or fail rowid", schema: `CREATE VIRTUAL TABLE ft USING fts5(b); INSERT INTO ft(rowid, b) VALUES (1, 'seed')`,
		stmt: `INSERT OR FAIL INTO ft(rowid, b) VALUES (2, 'new'), (1, 'dup')`, check: `SELECT group_concat(id || ':' || c0, '|') FROM ft_content`, integrity: "ft"},
}

// halfState is what c holds after hc ran: its check, and the FTS5
// integrity check.
func halfState(t *testing.T, c *conn, hc halfCase) string {
	t.Helper()
	s := "<nil>"
	if v := queryOne(t, c, hc.check)[0]; v != nil {
		s = fmt.Sprint(v)
	}
	if hc.integrity != "" {
		err := c.c.Exec(`INSERT INTO ` + hc.integrity + `(` + hc.integrity + `) VALUES ('integrity-check')`)
		s += " | integrity " + extCode(err)
	}
	return s
}

func extCode(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return strconv.Itoa(e.ExtendedCode())
	}
	if err == nil {
		return "ok"
	}
	return err.Error()
}

// TestMergeHalfWrite: each statement of halfCases gives, merged between two
// writes that succeed, the error and the rows it gives run alone, and the
// writes beside it commit.
func TestMergeHalfWrite(t *testing.T) {
	for _, hc := range halfCases {
		t.Run(hc.name, func(t *testing.T) {
			alone := batchConn(t)
			if err := alone.c.Exec(hc.schema); err != nil {
				t.Fatal(err)
			}
			aloneErr := alone.c.Exec(hc.stmt)
			if aloneErr == nil {
				t.Fatalf("alone, %s succeeds: the case sets up nothing", hc.stmt)
			}
			want := halfState(t, alone, hc)

			c := batchConn(t)
			if err := c.c.Exec(hc.schema + `; CREATE TABLE beside(x)`); err != nil {
				t.Fatal(err)
			}
			pre, r, post := batchReq(`INSERT INTO beside VALUES (1)`), batchReq(hc.stmt), batchReq(`INSERT INTO beside VALUES (2)`)
			if back := c.runBatch([]*request{pre, r, post}); len(back) != 0 {
				t.Fatalf("%d requests back to the queue", len(back))
			}
			if got, want := extCode(r.err), extCode(aloneErr); got != want {
				t.Errorf("merged, %s gives %s (%v), alone %s (%v)", hc.stmt, got, r.err, want, aloneErr)
			}
			if pre.err != nil || post.err != nil {
				t.Errorf("the writes beside it: %v, %v", pre.err, post.err)
			}
			if n := batchCount(t, c, `SELECT count(*) FROM beside`); n != 2 {
				t.Errorf("%d rows beside it, want 2", n)
			}
			if got := halfState(t, c, hc); got != want {
				t.Errorf("merged it leaves %s, alone %s", got, want)
			}
		})
	}
}

// TestMergeHalfWriteExec: the same through database/sql, for a STRICT table
// and an FTS5 table: the statement waits behind a transaction and merges.
func TestMergeHalfWriteExec(t *testing.T) {
	for _, i := range []int{0, 8} {
		hc := halfCases[i]
		t.Run(hc.name, func(t *testing.T) {
			db := mOpen(t, "file:"+mPath(t)+asSQLite)
			mExec(t, db, schemaH+"; "+hc.schema)
			err := behind(t, db, func() error {
				_, err := db.Exec(hc.stmt)
				return err
			})
			if err == nil {
				t.Fatalf("merged, %s succeeds", hc.stmt)
			}
			c, err := db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.Raw(func(dc any) error {
				want := map[int]string{0: "<nil>", 8: "seed | integrity ok"}[i]
				if got := halfState(t, dc.(*conn), hc); got != want {
					t.Errorf("merged it leaves %s, want %s", got, want)
				}
				return nil
			})
		})
	}
}

// TestMergeCorrupt: a statement that finds the database corrupt (exactly
// SQLITE_CORRUPT) inside a transaction leaves SQLite refusing every write of
// that transaction, and its COMMIT. Alone it gets SQLITE_CORRUPT and its
// transaction rolls back, so merged it ends the batch's transaction as other
// such failures do: the write before it gets SQLITE_ABORT_ROLLBACK, the one
// after it goes back to the queue and succeeds on its own.
func TestMergeCorrupt(t *testing.T) {
	p := mPath(t)
	db := mOpen(t, "file:"+p+"?_pragma=journal_mode(delete)")
	mExec(t, db, `CREATE TABLE good(x); CREATE TABLE bad(x)`)
	db.Close()
	corruptRoot(t, p, "bad")
	c := corruptConn(t, p)
	if err := c.c.Exec(`INSERT INTO bad VALUES (0)`); extCode(err) != "11" {
		t.Fatalf("alone, the insert into the corrupt table: %v, want SQLITE_CORRUPT", err)
	}

	r1, r2, r3 := batchReq(`INSERT INTO good VALUES (1)`), batchReq(`INSERT INTO bad VALUES (2)`), batchReq(`INSERT INTO good VALUES (3)`)
	back := c.runBatch([]*request{r1, r2, r3})
	if got := extCode(r2.err); got != "11" {
		t.Errorf("the insert into the corrupt table: %v, want SQLITE_CORRUPT", r2.err)
	}
	if got := extCode(r1.err); got != strconv.Itoa(ABORT_ROLLBACK) {
		t.Errorf("the write before it: %v, want SQLITE_ABORT_ROLLBACK", r1.err)
	}
	if len(back) != 1 || back[0] != r3 {
		t.Fatalf("back to the queue: %d requests, want the write after it", len(back))
	}
	if r3.err != nil {
		t.Errorf("the write after it, back to the queue: %v", r3.err)
	}
	if back := c.runBatch(back); len(back) != 0 || r3.err != nil {
		t.Errorf("the write after it, run again from the queue: %v (%d back)", r3.err, len(back))
	}
	if got := queryOne(t, c, `SELECT group_concat(x) FROM good`)[0]; fmt.Sprint(got) != "3" {
		t.Errorf("good holds %v, want 3", got)
	}
}

// corruptRoot gives the root page of table an unknown page type: reading
// the page gives SQLITE_CORRUPT.
func corruptRoot(t *testing.T, p, table string) {
	t.Helper()
	db := mOpen(t, "file:"+p+"?_pragma=journal_mode(delete)")
	root := mCount(t, db, `SELECT rootpage FROM sqlite_schema WHERE name = '`+table+`'`)
	size := mCount(t, db, `PRAGMA page_size`)
	db.Close()
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(binary.BigEndian.AppendUint32(nil, 0xffffffff), int64((root-1)*size)); err != nil {
		t.Fatal(err)
	}
}

func corruptConn(t *testing.T, p string) *conn {
	t.Helper()
	cn, err := NewConnector("file:" + p + "?_pragma=journal_mode(delete)")
	if err != nil {
		t.Fatal(err)
	}
	dc, err := cn.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	c := dc.(*conn)
	t.Cleanup(func() { c.Close() })
	return c
}

// TestMergeCorruptPrepare: SQLite runs statements of its own as it prepares
// one, and FTS5 reads its config table as the connection first uses the
// table. When that read finds the database corrupt, SQLite refuses the
// other writes of the transaction as after a step that did: the prepare
// ends the batch, the write before it gets SQLITE_ABORT_ROLLBACK, and the
// one after it goes back to the queue and succeeds on its own. With nothing
// after it, the write before it gets SQLITE_ABORT_ROLLBACK too, not the
// error of a COMMIT.
func TestMergeCorruptPrepare(t *testing.T) {
	for _, after := range []bool{true, false} {
		t.Run(fmt.Sprintf("write after it %v", after), func(t *testing.T) {
			p := mPath(t)
			db := mOpen(t, "file:"+p+"?_pragma=journal_mode(delete)")
			mExec(t, db, `CREATE TABLE good(x); CREATE VIRTUAL TABLE ft USING fts5(b)`)
			db.Close()
			corruptRoot(t, p, "ft_config")
			if err := corruptConn(t, p).c.Exec(`INSERT INTO ft VALUES ('x')`); extCode(err) != "11" {
				t.Fatalf("alone, the insert into ft: %v, want SQLITE_CORRUPT", err)
			}

			c := corruptConn(t, p)
			r1, r2, r3 := batchReq(`INSERT INTO good VALUES (1)`), batchReq(`INSERT INTO ft VALUES ('x')`), batchReq(`INSERT INTO good VALUES (3)`)
			batch := []*request{r1, r2}
			if after {
				batch = append(batch, r3)
			}
			back := c.runBatch(batch)
			if got := extCode(r2.err); got != "11" {
				t.Errorf("the insert into ft: %v, want SQLITE_CORRUPT", r2.err)
			}
			if got := extCode(r1.err); got != strconv.Itoa(ABORT_ROLLBACK) {
				t.Errorf("the write before it: %v, want SQLITE_ABORT_ROLLBACK", r1.err)
			}
			if !after {
				if len(back) != 0 {
					t.Errorf("%d requests back to the queue, want none", len(back))
				}
				return
			}
			if len(back) != 1 || back[0] != r3 {
				t.Fatalf("back to the queue: %d requests, want the write after it (it got %v)", len(back), r3.err)
			}
			if back := c.runBatch(back); len(back) != 0 || r3.err != nil {
				t.Errorf("the write after it, run again from the queue: %v (%d back)", r3.err, len(back))
			}
			if got := queryOne(t, c, `SELECT group_concat(x) FROM good`)[0]; fmt.Sprint(got) != "3" {
				t.Errorf("good holds %v, want 3", got)
			}
		})
	}
}
