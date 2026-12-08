// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The tests of this file are about writes that fire triggers of the main
// schema: they merge, and give what they give alone. Writes a trigger of
// the temp schema may make, and triggers that read what only their
// connection has, do not merge.

// trigDB opens a database with the tables h (queue holds the write lock
// with it), t and log, and the triggers in schema, with n+1 connections
// open that read the schema, and gives the path Stats names it by.
func trigDB(t *testing.T, dsn string, n int, schema string) (*sql.DB, string) {
	t.Helper()
	db := mOpen(t, dsn)
	mExec(t, db, schemaH)
	mExec(t, db, `CREATE TABLE t(id INTEGER PRIMARY KEY, x);
		CREATE TABLE log(id INTEGER PRIMARY KEY AUTOINCREMENT, op, x);
		INSERT INTO log(id, op, x) VALUES (1000, 'start', NULL)`)
	if schema != "" {
		mExec(t, db, schema)
	}
	db.SetMaxIdleConns(n + 1)
	openAll(t, db, n+1)
	return db, statsOf(t, db).path
}

// mergedNow is how many writes group commit merged on the file at path.
func mergedNow(t *testing.T, path string) int64 {
	t.Helper()
	return fileStats(t, path).Writes.Merged
}

// Inserts, updates and deletes whose triggers write tables of the main
// database merge. Each caller gets the rows its own statement changed and
// the rowid it inserted, not those of the triggers, and the triggers'
// rows commit with them.
func TestMergeTriggerWrites(t *testing.T) {
	const n = 16
	db, path := trigDB(t, mPath(t), n, `
		CREATE TRIGGER t_ins AFTER INSERT ON t BEGIN
			INSERT INTO log(op, x) VALUES ('ins', new.x);
			INSERT INTO log(op, x) VALUES ('ins2', new.x);
		END;
		CREATE TRIGGER t_upd AFTER UPDATE ON t BEGIN INSERT INTO log(op, x) VALUES ('upd', new.x); END;
		CREATE TRIGGER t_del BEFORE DELETE ON t BEGIN INSERT INTO log(op, x) VALUES ('del', old.x); END`)
	type res struct{ id, n int64 }
	got := make([]res, n)
	round := func(what, q string, arg func(i int) any) {
		t.Helper()
		m0 := mergedNow(t, path)
		queue(t, db, n, func(i int) error {
			r, err := db.Exec(q, arg(i))
			if err != nil {
				return err
			}
			id, _ := r.LastInsertId()
			k, _ := r.RowsAffected()
			got[i] = res{id, k}
			return nil
		})
		if m := mergedNow(t, path) - m0; m != n {
			t.Fatalf("%s: %d of %d writes merged", what, m, n)
		}
	}

	round("insert", `INSERT INTO t(x) VALUES (?)`, func(i int) any { return i })
	for i, r := range got {
		var id int64
		if err := db.QueryRow(`SELECT id FROM t WHERE x = ?`, i).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if r.id != id || r.n != 1 {
			t.Errorf("insert %d: LastInsertId %d RowsAffected %d, want %d and 1", i, r.id, r.n, id)
		}
	}
	round("update", `UPDATE t SET x = x + 100 WHERE x = ?`, func(i int) any { return i })
	for i, r := range got {
		// The rowids of the triggers' rows are from 1001: an update inserts
		// no row of its own.
		if r.id >= 1000 || r.n != 1 {
			t.Errorf("update %d: LastInsertId %d RowsAffected %d", i, r.id, r.n)
		}
	}
	round("delete", `DELETE FROM t WHERE x = ?`, func(i int) any { return i + 100 })
	for i, r := range got {
		if r.id >= 1000 || r.n != 1 {
			t.Errorf("delete %d: LastInsertId %d RowsAffected %d", i, r.id, r.n)
		}
	}
	for op, want := range map[string]int{"ins": n, "ins2": n, "upd": n, "del": n} {
		if c := mCount(t, db, fmt.Sprintf(`SELECT count(DISTINCT x) FROM log WHERE op = '%s'`, op)); c != want {
			t.Errorf("%d distinct %s rows in log, want %d", c, op, want)
		}
	}
	if c := mCount(t, db, `SELECT count(*) FROM t`); c != 0 {
		t.Errorf("%d rows left in t", c)
	}
}

// A trigger that reads what only its connection has keeps the write that
// fires it on its own connection: last_insert_rowid(), changes(),
// total_changes(), a table of SQLite's pragma module.
func TestMergeTriggerReadsConnection(t *testing.T) {
	for _, read := range []string{"last_insert_rowid()", "changes()", "total_changes()", "(SELECT data_version FROM pragma_data_version)"} {
		t.Run(read, func(t *testing.T) {
			const n = 8
			db, path := trigDB(t, mPath(t), n, `CREATE TRIGGER t_ins AFTER INSERT ON t BEGIN
				INSERT INTO log(op, x) VALUES ('ins', `+read+`); END`)
			m0 := mergedNow(t, path)
			queue(t, db, n, func(i int) error {
				_, err := db.Exec(`INSERT INTO t(x) VALUES (?)`, i)
				return err
			})
			if m := mergedNow(t, path) - m0; m != 0 {
				t.Fatalf("%d writes merged", m)
			}
			if c := mCount(t, db, `SELECT count(*) FROM log WHERE op = 'ins'`); c != n {
				t.Fatalf("%d rows in log, want %d", c, n)
			}
		})
	}
}

// A connection with a temporary trigger never merges, also one of the same
// name as a trigger of the main schema: both fire on its writes, and only
// the main one on the writes of the others, merged.
func TestMergeTempTriggerOfSameName(t *testing.T) {
	const n = 8
	db, path := trigDB(t, mPath(t), n+1, `CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log(op, x) VALUES ('main', new.x); END`)
	ctx := context.Background()
	a, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	mExec(t, a, `CREATE TEMP TRIGGER tr AFTER INSERT ON main.t BEGIN INSERT INTO log(op, x) VALUES ('temp', new.x); END`)
	m0 := mergedNow(t, path)
	queue(t, db, n+1, func(i int) error {
		if i == n {
			_, err := a.ExecContext(ctx, `INSERT INTO t(x) VALUES (?)`, -1)
			return err
		}
		_, err := db.Exec(`INSERT INTO t(x) VALUES (?)`, i)
		return err
	})
	if m := mergedNow(t, path) - m0; m != n {
		t.Errorf("%d writes merged, want the %d of the other connections", m, n)
	}
	for q, want := range map[string]int{
		`SELECT count(*) FROM log WHERE op = 'main'`:            n + 1,
		`SELECT count(*) FROM log WHERE op = 'temp'`:            1,
		`SELECT count(*) FROM log WHERE op = 'temp' AND x = -1`: 1,
	} {
		if c := mCount(t, db, q); c != want {
			t.Errorf("%s: %d, want %d", q, c, want)
		}
	}
}

// A connection that runs a batch with a temporary trigger in its temp
// schema, whatever table it is on, sends back a statement whose trigger
// writes: on it, a trigger that fires may be its own.
func TestMergeLeaderWithTempTrigger(t *testing.T) {
	c := batchConn(t)
	if err := c.c.Exec(`CREATE TABLE t(x); CREATE TABLE log(x); CREATE TABLE other(x);
		CREATE TRIGGER t_log AFTER INSERT ON t BEGIN INSERT INTO log VALUES (new.x); END`); err != nil {
		t.Fatal(err)
	}
	plain := batchReq(`INSERT INTO other VALUES (1)`)
	if back := c.runBatch([]*request{plain}); len(back) != 0 || plain.err != nil {
		t.Fatalf("without a temp trigger: back %d, %v", len(back), plain.err)
	}
	fires := batchReq(`INSERT INTO t VALUES (1)`)
	if back := c.runBatch([]*request{fires}); len(back) != 0 || fires.err != nil {
		t.Fatalf("a write of a main trigger, without a temp trigger: back %d, %v", len(back), fires.err)
	}
	if err := c.c.Exec(`CREATE TEMP TRIGGER other_noop AFTER INSERT ON main.other BEGIN SELECT 1; END`); err != nil {
		t.Fatal(err)
	}
	fires = batchReq(`INSERT INTO t VALUES (2)`)
	if back := c.runBatch([]*request{fires}); len(back) != 1 || back[0] != fires {
		t.Fatalf("a write of a main trigger on a connection with a temp trigger ran there: back %d, %v", len(back), fires.err)
	}
	plain = batchReq(`INSERT INTO t2 VALUES (1)`)
	if err := c.c.Exec(`CREATE TABLE t2(x)`); err != nil {
		t.Fatal(err)
	}
	if back := c.runBatch([]*request{plain}); len(back) != 0 || plain.err != nil {
		t.Fatalf("a write that fires no trigger: back %d, %v", len(back), plain.err)
	}
	if n := batchCount(t, c, `SELECT count(*) FROM log`); n != 1 {
		t.Fatalf("%d rows in log, want 1", n)
	}
}

// The temporary trigger an init makes is on every connection of the
// connector, and none of them merges: each write fires it once, on its
// own connection.
func TestMergeTempTriggerOfInit(t *testing.T) {
	const n = 8
	p := mPath(t)
	_, _ = trigDB(t, "file:"+p, 0, `CREATE TABLE audit(x);
		CREATE TRIGGER t_log AFTER INSERT ON t BEGIN INSERT INTO log(op, x) VALUES ('main', new.x); END`)
	db := ruledDB(t, "file:"+p, WithInit(func(ctx context.Context, c InitConn) error {
		_, err := c.ExecContext(ctx, `CREATE TEMP TRIGGER audit AFTER INSERT ON main.t BEGIN INSERT INTO audit VALUES (new.x); END`)
		return err
	}))
	db.SetMaxIdleConns(n + 1)
	path := statsOf(t, db).path
	m0 := mergedNow(t, path)
	queue(t, db, n, func(i int) error {
		_, err := db.Exec(`INSERT INTO t(x) VALUES (?)`, i)
		return err
	})
	if m := mergedNow(t, path) - m0; m != 0 {
		t.Errorf("%d writes merged", m)
	}
	if c := mCount(t, db, `SELECT count(DISTINCT x) FROM audit`); c != n || mCount(t, db, `SELECT count(*) FROM audit`) != n {
		t.Errorf("audit has %d distinct rows, want %d once each", c, n)
	}
	if c := mCount(t, db, `SELECT count(*) FROM log WHERE op = 'main'`); c != n {
		t.Errorf("log has %d rows, want %d", c, n)
	}
}

// An INSTEAD OF trigger on a view of the main schema that writes tables of
// the main database merges, and gives what it gives alone.
func TestMergeInsteadOfTrigger(t *testing.T) {
	const n = 8
	db, path := trigDB(t, mPath(t), n, `CREATE TABLE u(id INTEGER PRIMARY KEY, x);
		INSERT INTO u(id, x) VALUES (1000, NULL);
		CREATE VIEW v AS SELECT id, x FROM u;
		CREATE TRIGGER v_ins INSTEAD OF INSERT ON v BEGIN
			INSERT INTO u(x) VALUES (new.x);
			INSERT INTO log(op, x) VALUES ('v', new.x);
		END`)
	alone := mExec(t, db, `INSERT INTO v(x) VALUES (?)`, -1)
	wantN, _ := alone.RowsAffected()
	m0 := mergedNow(t, path)
	queue(t, db, n, func(i int) error {
		r, err := db.Exec(`INSERT INTO v(x) VALUES (?)`, i)
		if err != nil {
			return err
		}
		id, _ := r.LastInsertId()
		k, _ := r.RowsAffected()
		if id >= 1000 || k != wantN {
			t.Errorf("insert %d: LastInsertId %d RowsAffected %d, want under 1000 and %d", i, id, k, wantN)
		}
		return nil
	})
	if m := mergedNow(t, path) - m0; m != n {
		t.Errorf("%d of %d writes merged", m, n)
	}
	if c := mCount(t, db, `SELECT count(*) FROM u WHERE x >= 0`); c != n {
		t.Errorf("u has %d rows, want %d", c, n)
	}
	if c := mCount(t, db, `SELECT count(*) FROM log WHERE op = 'v'`); c != n+1 {
		t.Errorf("log has %d rows, want %d", c, n+1)
	}
}

// The triggers of the batch tests: an AFTER INSERT trigger that writes log
// and then stops the statement as the value asks, and a BEFORE INSERT
// trigger that writes log and skips the row.
const raiseSchema = `CREATE TABLE t(id INTEGER PRIMARY KEY, x);
	CREATE TABLE log(id INTEGER PRIMARY KEY, x);
	CREATE TRIGGER t_after AFTER INSERT ON t BEGIN
		INSERT INTO log(x) VALUES (new.x);
		SELECT RAISE(ABORT, 'abort') WHERE new.x = 'abort';
		SELECT RAISE(FAIL, 'fail') WHERE new.x = 'fail';
		SELECT RAISE(ROLLBACK, 'rollback') WHERE new.x = 'rollback';
	END;
	CREATE TRIGGER t_before BEFORE INSERT ON t WHEN new.x = 'ignore' BEGIN
		INSERT INTO log(x) VALUES ('ignored');
		SELECT RAISE(IGNORE);
	END`

// What a statement gave.
type outcomeOf struct {
	code   int // the extended code of its error, 0 for none
	id, n  int64
	failed bool
}

// rows lists the rows of t and of log, for comparing two databases.
func rowsOf(t *testing.T, c *conn) string {
	t.Helper()
	var out string
	for _, q := range []string{`SELECT id, x FROM t ORDER BY id`, `SELECT id, x FROM log ORDER BY id`} {
		s, _, err := c.c.Prepare(q)
		if err != nil {
			t.Fatal(err)
		}
		for {
			row, err := s.Step()
			if err != nil {
				t.Fatal(err)
			}
			if !row {
				break
			}
			x, err := s.ColumnText(1)
			if err != nil {
				t.Fatal(err)
			}
			out += fmt.Sprintf("(%d %s)", s.ColumnInt64(0), x)
		}
		s.Finalize()
		out += ";"
	}
	return out
}

// A batch whose statements fire triggers that write and then RAISE: each
// statement gets what it gets alone, and the database ends as it does
// with each statement run alone in turn. RAISE(IGNORE) skips the row,
// RAISE(ABORT) undoes the statement, RAISE(FAIL) keeps the rows before it.
func TestMergeTriggerRaiseMatchesAlone(t *testing.T) {
	stmts := []string{
		`INSERT INTO t(x) VALUES ('a')`,
		`INSERT INTO t(x) VALUES ('b'), ('abort')`,
		`INSERT INTO t(x) VALUES ('c'), ('fail'), ('d')`,
		`INSERT INTO t(x) VALUES ('e'), ('ignore'), ('f')`,
		`INSERT INTO t(x) VALUES ('g')`,
	}
	alone := batchConn(t)
	if err := alone.c.Exec(raiseSchema); err != nil {
		t.Fatal(err)
	}
	want := make([]outcomeOf, len(stmts))
	for i, q := range stmts {
		alone.c.SetLastInsertRowID(0)
		err := alone.c.Exec(q)
		want[i] = outcomeOf{code: codeOf(err), id: alone.c.LastInsertRowID(), failed: err != nil}
		if err == nil {
			want[i].n = alone.c.Changes()
		}
	}
	c := batchConn(t)
	if err := c.c.Exec(raiseSchema); err != nil {
		t.Fatal(err)
	}
	reqs := make([]*request, len(stmts))
	for i, q := range stmts {
		reqs[i] = batchReq(q)
	}
	if back := c.runBatch(reqs); len(back) != 0 {
		t.Fatalf("%d statements sent back", len(back))
	}
	for i, r := range reqs {
		got := outcomeOf{code: codeOf(r.err), id: r.lastID, failed: r.err != nil}
		if r.err == nil {
			got.n = r.res.n
		}
		if got != want[i] {
			t.Errorf("%s: merged %+v (%v), alone %+v", stmts[i], got, r.err, want[i])
		}
	}
	if a, m := rowsOf(t, alone), rowsOf(t, c); a != m {
		t.Errorf("alone the database ends\n%s\nmerged\n%s", a, m)
	}
}

// RAISE(ROLLBACK) of a trigger ends the transaction of the batch: the
// statement gets what it gets alone, those that ran before it
// SQLITE_ABORT_ROLLBACK, and those after it go back to the queue.
func TestMergeTriggerRaiseRollback(t *testing.T) {
	c := batchConn(t)
	if err := c.c.Exec(raiseSchema); err != nil {
		t.Fatal(err)
	}
	alone := batchConn(t)
	if err := alone.c.Exec(raiseSchema); err != nil {
		t.Fatal(err)
	}
	const stop = `INSERT INTO t(x) VALUES ('h'), ('rollback')`
	wantCode := codeOf(alone.c.Exec(stop))
	before, end, after := batchReq(`INSERT INTO t(x) VALUES ('a')`), batchReq(stop), batchReq(`INSERT INTO t(x) VALUES ('z')`)
	back := c.runBatch([]*request{before, end, after})
	if len(back) != 1 || back[0] != after {
		t.Fatalf("back %v, want the statement after", back)
	}
	if got := codeOf(end.err); got != wantCode || wantCode == 0 {
		t.Errorf("RAISE(ROLLBACK): %v, alone code %d", end.err, wantCode)
	}
	var e *Error
	if !errors.As(before.err, &e) || e.ExtendedCode() != ABORT_ROLLBACK || !errors.Is(before.err, end.err) {
		t.Errorf("the statement before: %v, want SQLITE_ABORT_ROLLBACK over %v", before.err, end.err)
	}
	if got := rowsOf(t, c); got != ";;" {
		t.Errorf("the database has %s", got)
	}
}

// recursive_triggers from the DSN is on every connection of the key: a
// REPLACE that deletes a row fires the DELETE trigger, merged as alone. A
// connection that set it with a PRAGMA no longer merges.
func TestMergeRecursiveTriggers(t *testing.T) {
	const n = 8
	db, path := trigDB(t, "file:"+mPath(t)+"?_pragma=recursive_triggers(1)", n, `CREATE UNIQUE INDEX t_x ON t(x);
		CREATE TRIGGER t_del AFTER DELETE ON t BEGIN INSERT INTO log(op, x) VALUES ('del', old.x); END`)
	for i := range n {
		mExec(t, db, `INSERT INTO t(x) VALUES (?)`, i)
	}
	m0 := mergedNow(t, path)
	queue(t, db, n, func(i int) error {
		_, err := db.Exec(`REPLACE INTO t(x) VALUES (?)`, i)
		return err
	})
	if m := mergedNow(t, path) - m0; m != n {
		t.Errorf("%d of %d writes merged", m, n)
	}
	if c := mCount(t, db, `SELECT count(*) FROM log WHERE op = 'del'`); c != n {
		t.Errorf("%d DELETE triggers fired, want %d", c, n)
	}

	ctx := context.Background()
	a, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	mExec(t, a, `PRAGMA recursive_triggers = 0`)
	m0 = mergedNow(t, path)
	queue(t, db, 1, func(int) error {
		_, err := a.ExecContext(ctx, `REPLACE INTO t(x) VALUES (0)`)
		return err
	})
	if m := mergedNow(t, path) - m0; m != 0 {
		t.Errorf("the write of a connection that set recursive_triggers merged")
	}
	if c := mCount(t, db, `SELECT count(*) FROM log WHERE op = 'del'`); c != n {
		t.Errorf("%d DELETE triggers fired, want %d: the connection has them off", c, n)
	}
}

// Another connection drops and makes the trigger again, in one transaction,
// while writers merge, the body switching between one that reads
// last_insert_rowid() and one that does not. No write is lost or runs
// twice: each row of t gets exactly one row of the trigger. A row of the
// trigger that reads last_insert_rowid() holds the rowid of the insert that
// fired it, merged or not. That a statement SQLite prepares again with a
// trigger that reads its connection no longer merges is
// TestMergeAfterSchemaChange: here the merges are only logged, as they
// depend on when the trigger changes.
func TestMergeTriggerChangedWhileWriting(t *testing.T) {
	const writers, each = 8, 150
	p := mPath(t)
	db, path := trigDB(t, "file:"+p, writers, `CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log(op, x) VALUES ('a', new.x); END`)
	other := mOpen(t, "file:"+p)
	other.SetMaxOpenConns(1)
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Go(func() {
		bodies := []string{`INSERT INTO log(op, x) VALUES ('a', new.x)`, `INSERT INTO log(op, x) VALUES ('b' || last_insert_rowid(), new.x)`}
		for k := 0; !stop.Load(); k++ {
			if _, err := other.Exec(`BEGIN IMMEDIATE; DROP TRIGGER tr; CREATE TRIGGER tr AFTER INSERT ON t BEGIN ` + bodies[k%2] + `; END; COMMIT`); err != nil {
				t.Error(err)
				other.Exec(`ROLLBACK`)
				return
			}
			time.Sleep(200 * time.Microsecond)
		}
	})
	m0 := mergedNow(t, path)
	var ww sync.WaitGroup
	for w := range writers {
		ww.Go(func() {
			for i := range each {
				if _, err := db.Exec(`INSERT INTO t(x) VALUES (?)`, w*each+i); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	ww.Wait()
	stop.Store(true)
	wg.Wait()
	if c := mCount(t, db, `SELECT count(*) FROM t`); c != writers*each {
		t.Fatalf("%d rows, want %d", c, writers*each)
	}
	if c := mCount(t, db, `SELECT count(*) FROM t WHERE (SELECT count(*) FROM log WHERE log.x = t.x) <> 1`); c != 0 {
		t.Fatalf("%d rows without exactly one row of the trigger", c)
	}
	if c := mCount(t, db, `SELECT count(*) FROM log JOIN t ON log.x = t.x WHERE log.op GLOB 'b*' AND log.op <> 'b' || t.id`); c != 0 {
		t.Fatalf("%d rows of the trigger that reads last_insert_rowid() hold another rowid", c)
	}
	t.Logf("%d of %d writes merged, %d fired the trigger that reads last_insert_rowid()", mergedNow(t, path)-m0, writers*each, mCount(t, db, `SELECT count(*) FROM log WHERE op GLOB 'b*'`))
}

// The sync triggers of an FTS5 table with external content write the FTS5
// table: the writes merge, and the index holds what the table holds.
func TestMergeFTS5ExternalContent(t *testing.T) {
	const n = 16
	db, path := trigDB(t, mPath(t), n, `CREATE TABLE docs(id INTEGER PRIMARY KEY, body TEXT);
		CREATE VIRTUAL TABLE fts USING fts5(body, content='docs', content_rowid='id');
		CREATE TRIGGER docs_ai AFTER INSERT ON docs BEGIN
			INSERT INTO fts(rowid, body) VALUES (new.id, new.body);
		END;
		CREATE TRIGGER docs_ad AFTER DELETE ON docs BEGIN
			INSERT INTO fts(fts, rowid, body) VALUES ('delete', old.id, old.body);
		END;
		CREATE TRIGGER docs_au AFTER UPDATE ON docs BEGIN
			INSERT INTO fts(fts, rowid, body) VALUES ('delete', old.id, old.body);
			INSERT INTO fts(rowid, body) VALUES (new.id, new.body);
		END`)
	for _, q := range []string{
		`INSERT INTO docs(id, body) VALUES (?1, 'word' || ?1 || ' common')`,
		`UPDATE docs SET body = 'changed' || ?1 || ' common' WHERE id = ?1`,
		`DELETE FROM docs WHERE id = ?1 AND ?1 % 2 = 0`,
	} {
		m0 := mergedNow(t, path)
		queue(t, db, n, func(i int) error {
			_, err := db.Exec(q, i+1)
			return err
		})
		if m := mergedNow(t, path) - m0; m != n {
			t.Errorf("%s: %d of %d writes merged", q, m, n)
		}
	}
	mExec(t, db, `INSERT INTO fts(fts, rank) VALUES ('integrity-check', 1)`)
	if c := mCount(t, db, `SELECT count(*) FROM fts WHERE fts MATCH 'common'`); c != n/2 {
		t.Errorf("MATCH finds %d rows, want %d", c, n/2)
	}
	if c := mCount(t, db, `SELECT count(*) FROM fts WHERE fts MATCH 'changed3'`); c != 1 {
		t.Errorf("MATCH finds %d updated rows, want 1", c)
	}
	if c := mCount(t, db, `SELECT count(*) FROM fts WHERE fts MATCH 'word3'`); c != 0 {
		t.Errorf("MATCH finds %d old rows, want 0", c)
	}
}

// TrackSQL counts a merged write that fires a trigger as one call that
// changed one row, with the work SQLite did for it alone.
func TestTrackSQLMergedTrigger(t *testing.T) {
	trackOn(t)
	const n = 16
	db, path := trigDB(t, mPath(t), n, `CREATE TRIGGER t_ins AFTER INSERT ON t BEGIN INSERT INTO log(op, x) VALUES ('ins', new.x); END`)
	const ins = "INSERT INTO t(x) VALUES (?)"
	m0 := mergedNow(t, path)
	ResetSQLStats()
	queue(t, db, n, func(i int) error {
		_, err := db.Exec(ins, i)
		return err
	})
	if m := mergedNow(t, path) - m0; m != n {
		t.Fatalf("%d of %d writes merged", m, n)
	}
	s := sqlStat(t, path, ins)
	if s.Calls != n || s.Errors != 0 || s.RowsChanged != n || s.VMSteps == 0 {
		t.Errorf("merged: %+v", s)
	}
	ResetSQLStats()
	for i := range n {
		mExec(t, db, ins, n+i)
	}
	alone := sqlStat(t, path, ins)
	if alone.Calls != n || alone.RowsChanged != n || alone.VMSteps != s.VMSteps {
		t.Errorf("SQLite's work merged %+v, alone %+v", s, alone)
	}
}
