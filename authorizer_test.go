// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"bufio"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/liustack/sqlite/internal/csqlite"
	"github.com/liustack/sqlite/internal/queuehook"
	"github.com/liustack/sqlite/internal/replhook"
)

// isAuth says err is SQLite's SQLITE_AUTH.
func isAuth(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code() == AUTH
}

// An authorizer that denies ATTACH fails it with SQLITE_AUTH, also with the
// file name in a parameter, which SQLite does not tell the authorizer, and
// leaves the other statements alone.
func TestAuthorizerDeniesAttach(t *testing.T) {
	var mu sync.Mutex
	var files []string
	db := fOpen(t, "file:"+mPath(t), WithAuthorizer(func(a AuthAction, arg3, arg4, schema, trigger string) (AuthResult, error) {
		if a == ActionAttach {
			mu.Lock()
			files = append(files, arg3)
			mu.Unlock()
			return AuthDeny, nil
		}
		return AuthAllow, nil
	}))
	mExec(t, db, `CREATE TABLE t(x); INSERT INTO t VALUES (1), (2)`)
	other := filepath.Join(t.TempDir(), "other.db")
	if _, err := db.Exec(`ATTACH '` + other + `' AS o`); !isAuth(err) {
		t.Fatalf("ATTACH of a literal name: %v, want SQLITE_AUTH", err)
	}
	if _, err := db.Exec(`ATTACH ? AS o`, other); !isAuth(err) {
		t.Fatalf("ATTACH of a parameter: %v, want SQLITE_AUTH", err)
	}
	if _, err := os.Stat(other); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file of the ATTACH: %v", err)
	}
	if got := strings.Join(files, "|"); got != other+"|" {
		t.Errorf("the authorizer was told %q", got)
	}
	if n := mCount(t, db, `SELECT count(*) FROM t`); n != 2 {
		t.Fatalf("SELECT count(*) = %d", n)
	}
	if got := fString(t, db, `SELECT group_concat(x) FROM t WHERE x > ?`, 0); got != "1,2" {
		t.Fatalf("SELECT = %q", got)
	}
}

// The statements the driver runs itself never reach the authorizer: the
// PRAGMAs of the DSN and those it reads, BEGIN and COMMIT of a transaction,
// and BEGIN, SAVEPOINT, RELEASE and COMMIT of a batch of group commit. A
// rule that denies all of them leaves the driver working, and holds for
// the program's own.
func TestAuthorizerOwnStatements(t *testing.T) {
	var mu sync.Mutex
	seen := map[AuthAction][]string{}
	deny := map[AuthAction]bool{ActionTransaction: true, ActionSavepoint: true, ActionPragma: true, ActionAttach: true, ActionDetach: true}
	rules := WithAuthorizer(func(a AuthAction, arg3, arg4, schema, trigger string) (AuthResult, error) {
		mu.Lock()
		seen[a] = append(seen[a], arg3+" "+arg4)
		mu.Unlock()
		if deny[a] {
			return AuthDeny, nil
		}
		return AuthAllow, nil
	})
	p := mPath(t)
	db := fOpen(t, "file:"+p+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)&_pragma=wal_autocheckpoint(2)", rules)
	db.SetMaxOpenConns(12)
	mExec(t, db, `CREATE TABLE t(id INTEGER PRIMARY KEY, v BLOB); CREATE TABLE h(x)`)

	// A transaction, and one that only reads.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	mExec(t, tx, `INSERT INTO t(v) VALUES (zeroblob(10000))`)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	rtx, err := db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := rtx.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("count %d, %v", n, err)
	}
	if err := rtx.Rollback(); err != nil {
		t.Fatal(err)
	}

	// Group commit: writes queued behind a transaction of the same
	// connector run in one batch.
	sc, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var wl *writeLock
	sc.Raw(func(dc any) error { wl = dc.(*conn).wl; return nil })
	sc.Close()
	commits0, merged0 := wl.stats.commits.Load(), wl.stats.merged.Load()
	release := holdWrites(t, db)
	const writers = 8
	errs := make(chan error, writers)
	for range writers {
		go func() {
			_, err := db.Exec(`INSERT INTO t(v) VALUES (zeroblob(10000))`)
			errs <- err
		}()
	}
	release(writers)
	for range writers {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if c, m := wl.stats.commits.Load()-commits0, wl.stats.merged.Load()-merged0; c != 1 || m != writers {
		t.Errorf("%d batch commits of %d statements, want 1 of %d", c, m, writers)
	}
	if n := mCount(t, db, `SELECT count(*) FROM t`); n != writers+1 {
		t.Fatalf("%d rows, want %d", n, writers+1)
	}

	// What the driver did came to the authorizer as nothing.
	mu.Lock()
	for _, a := range []AuthAction{ActionTransaction, ActionSavepoint, ActionPragma} {
		if len(seen[a]) > 0 {
			t.Errorf("action %d reached the authorizer: %q", a, seen[a])
		}
	}
	mu.Unlock()

	// The program's own are denied.
	for _, q := range []string{`BEGIN`, `SAVEPOINT s`, `PRAGMA user_version`, `PRAGMA user_version = 3`} {
		if _, err := db.Exec(q); !isAuth(err) {
			t.Errorf("%s: %v, want SQLITE_AUTH", q, err)
		}
	}
}

// Group commit merges writes only between connections of the same rules: a
// write of a connector with an authorizer never runs on a connection
// without one, nor the other way round. The rule here makes a column read
// as NULL (AuthIgnore), so a write that ran under the wrong rules stores
// the wrong value.
func TestAuthorizerOwnKey(t *testing.T) {
	ignore := WithAuthorizer(func(a AuthAction, table, column, schema, trigger string) (AuthResult, error) {
		if a == ActionRead && table == "s" && column == "secret" {
			return AuthIgnore, nil
		}
		return AuthAllow, nil
	})
	p := mPath(t)
	ruled := fOpen(t, "file:"+p, ignore)
	plain := fOpen(t, "file:"+p)
	other := fOpen(t, "file:"+p+"?_pragma=cache_size(-1000)")
	for _, db := range []*sql.DB{ruled, plain, other} {
		db.SetMaxOpenConns(8)
	}
	mExec(t, plain, `CREATE TABLE s(secret); INSERT INTO s VALUES ('x'); CREATE TABLE a(v, who)`)
	if got := fString(t, ruled, `SELECT ifnull(secret, 'null') FROM s`); got != "null" {
		t.Fatalf("the rule reads %q", got)
	}
	key := func(db *sql.DB) string {
		c, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		var k string
		c.Raw(func(dc any) error { k = dc.(*conn).key; return nil })
		return k
	}
	if key(ruled) == key(plain) {
		t.Fatal("a connector with an authorizer shares its key with one without")
	}
	sc, err := plain.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var wl *writeLock
	sc.Raw(func(dc any) error { wl = dc.(*conn).wl; return nil })
	sc.Close()
	commits0, merged0 := wl.stats.commits.Load(), wl.stats.merged.Load()

	const n = 4
	release := holdWrites(t, other)
	errs := make(chan error, 2*n)
	for i := range 2 * n {
		db, who := ruled, "ruled"
		if i%2 == 1 {
			db, who = plain, "plain"
		}
		go func() {
			_, err := db.Exec(`INSERT INTO a(v, who) SELECT secret, ? FROM s`, who)
			errs <- err
		}()
	}
	release(2 * n)
	for range 2 * n {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if c, m := wl.stats.commits.Load()-commits0, wl.stats.merged.Load()-merged0; c != 2 || m != 2*n {
		t.Errorf("%d batch commits of %d statements, want 2 of %d", c, m, 2*n)
	}
	for who, want := range map[string]string{"ruled": "null", "plain": "x"} {
		got := fString(t, plain, `SELECT group_concat(ifnull(v, 'null')) FROM a WHERE who = ?`, who)
		if got != strings.TrimSuffix(strings.Repeat(want+",", n), ",") {
			t.Errorf("the writes of %s stored %q", who, got)
		}
	}
}

// WithLimit(LimitAttached, 0) stops ATTACH, on every connection.
func TestLimitAttached(t *testing.T) {
	other := filepath.Join(t.TempDir(), "other.db")
	db := fOpen(t, "file:"+mPath(t), WithLimit(LimitAttached, 0))
	db.SetMaxOpenConns(2)
	c1, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	for _, c := range []interface {
		ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
	}{c1, db} {
		if _, err := c.ExecContext(t.Context(), `ATTACH ? AS o`, other); err == nil || !strings.Contains(err.Error(), "too many attached databases") {
			t.Fatalf("ATTACH: %v", err)
		}
	}
	// Without it, the same ATTACH works.
	free := fOpen(t, "file:"+mPath(t))
	c, err := free.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.ExecContext(t.Context(), `ATTACH ? AS o`, other); err != nil {
		t.Fatal(err)
	}
}

func TestLimitRefused(t *testing.T) {
	for name, opt := range map[string]Option{
		"negative limit": WithLimit(Limit(-1), 1),
		"unknown limit":  WithLimit(Limit(15), 1),
		"negative value": WithLimit(LimitLength, -1),
		"past a C int":   WithLimit(LimitLength, math.MaxInt32+1),
	} {
		if _, err := NewConnector(":memory:", opt); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := fOpen(t, ":memory:", WithLimit(LimitLength, math.MaxInt32)).Exec(`SELECT zeroblob(200)`); err != nil {
		t.Errorf("the largest limit, which SQLite lowers: %v", err)
	}
	db := fOpen(t, ":memory:", WithLimit(LimitLength, 100), WithLimit(LimitLength, 50))
	if _, err := db.Exec(`SELECT zeroblob(60)`); err == nil || !strings.Contains(err.Error(), "too big") {
		t.Errorf("a value past the later limit: %v", err)
	}
}

// WithDefensive stops PRAGMA writable_schema=ON: SQLite leaves it off
// without an error, and the schema cannot be written.
func TestDefensive(t *testing.T) {
	for _, defensive := range []bool{false, true} {
		var opts []Option
		if defensive {
			opts = append(opts, WithDefensive())
		}
		db := fOpen(t, "file:"+mPath(t), opts...)
		db.SetMaxOpenConns(1)
		mExec(t, db, `CREATE TABLE t(x)`)
		mExec(t, db, `PRAGMA writable_schema=ON`)
		on := mCount(t, db, `PRAGMA writable_schema`)
		_, err := db.Exec(`UPDATE sqlite_schema SET sql = sql WHERE name = 't'`)
		if defensive {
			if on != 0 || err == nil {
				t.Errorf("defensive: writable_schema %d, the write of the schema gave %v", on, err)
			}
		} else if on != 1 || err != nil {
			t.Errorf("not defensive: writable_schema %d, the write of the schema gave %v", on, err)
		}
	}
}

func allowAll(AuthAction, string, string, string, string) (AuthResult, error) { return AuthAllow, nil }

// A connector has one authorizer at most.
func TestAuthorizerOnce(t *testing.T) {
	resetRegistry(t)
	if _, err := NewConnector(":memory:", WithAuthorizer(allowAll), WithAuthorizer(allowAll)); err == nil {
		t.Error("two authorizers accepted")
	}
	if _, err := NewConnector(":memory:", Join(WithAuthorizer(allowAll), WithAuthorizer(allowAll))); err == nil {
		t.Error("two authorizers in a Join accepted")
	}
	if _, err := Open(":memory:", WithAuthorizer(allowAll), WithAuthorizer(allowAll)); err == nil {
		t.Error("Open with two authorizers succeeded")
	}
	if _, err := NewConnector(":memory:", WithAuthorizer(nil)); err == nil {
		t.Error("a nil authorizer accepted")
	}
	Register(WithAuthorizer(allowAll))
	if _, err := NewConnector(":memory:", WithAuthorizer(allowAll)); err == nil {
		t.Error("an authorizer beside a registered one accepted")
	}
	if _, err := NewConnector(":memory:"); err != nil {
		t.Error(err)
	}
}

// A panic or an error in the authorizer fails the statement it was asked
// about, and nothing else: the connection and its transaction go on.
func TestAuthorizerPanic(t *testing.T) {
	errNo := errors.New("not this one")
	db := fOpen(t, "file:"+mPath(t), WithAuthorizer(func(a AuthAction, table, column, schema, trigger string) (AuthResult, error) {
		if a == ActionRead && table == "boom" {
			panic("kaboom")
		}
		if a == ActionRead && table == "fail" {
			return AuthAllow, errNo
		}
		return AuthAllow, nil
	}))
	db.SetMaxOpenConns(1)
	mExec(t, db, `CREATE TABLE t(x); CREATE TABLE boom(x); CREATE TABLE fail(x)`)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	mExec(t, tx, `INSERT INTO t VALUES (1)`)
	err = tx.QueryRow(`SELECT x FROM boom`).Scan(new(any))
	if !isAuth(err) || !strings.Contains(err.Error(), "kaboom") {
		t.Errorf("a panic: %v", err)
	}
	_, err = tx.Exec(`INSERT INTO t SELECT x FROM fail`)
	if !isAuth(err) || !errors.Is(err, errNo) {
		t.Errorf("an error: %v", err)
	}
	mExec(t, tx, `INSERT INTO t VALUES (2)`)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := fString(t, db, `SELECT group_concat(x) FROM t`); got != "1,2" {
		t.Errorf("rows %q", got)
	}
	// A second panic is told too.
	if _, err := db.Exec(`INSERT INTO t SELECT x FROM boom`); !isAuth(err) || !strings.Contains(err.Error(), "kaboom") {
		t.Errorf("a panic again: %v", err)
	}
}

// The action codes, results and limits are SQLite's, as in sqlite3.h.
func TestAuthorizerConstantsMatchHeader(t *testing.T) {
	f, err := os.Open("engine/sqlite3.h")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	header := map[string]int{}
	// The action codes are the block from SQLITE_CREATE_INDEX to
	// SQLITE_RECURSIVE.
	actions := map[string]bool{}
	inActions := false
	re := regexp.MustCompile(`^#define (SQLITE_\w+)\s+(\d+)\b`)
	s := bufio.NewScanner(f)
	for s.Scan() {
		m := re.FindStringSubmatch(s.Text())
		if m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[2])
		header[m[1]] = n
		if m[1] == "SQLITE_CREATE_INDEX" {
			inActions = true
		}
		if inActions {
			actions[m[1]] = true
		}
		if m[1] == "SQLITE_RECURSIVE" {
			inActions = false
		}
	}
	for name, v := range authConstants() {
		got, ok := header[name]
		if !ok || got != v {
			t.Errorf("%s: %d here, %d (found %v) in sqlite3.h", name, v, got, ok)
		}
	}
	// Every action code and limit of the header has a constant.
	ours := authConstants()
	for name := range header {
		if (strings.HasPrefix(name, "SQLITE_LIMIT_") || actions[name]) && !hasKey(ours, name) {
			t.Errorf("%s has no constant", name)
		}
	}
}

func hasKey(m map[string]int, k string) bool { _, ok := m[k]; return ok }

var allActions = []struct {
	a AuthAction
	c string
}{
	{ActionCreateIndex, "SQLITE_CREATE_INDEX"}, {ActionCreateTable, "SQLITE_CREATE_TABLE"},
	{ActionCreateTempIndex, "SQLITE_CREATE_TEMP_INDEX"}, {ActionCreateTempTable, "SQLITE_CREATE_TEMP_TABLE"},
	{ActionCreateTempTrigger, "SQLITE_CREATE_TEMP_TRIGGER"}, {ActionCreateTempView, "SQLITE_CREATE_TEMP_VIEW"},
	{ActionCreateTrigger, "SQLITE_CREATE_TRIGGER"}, {ActionCreateView, "SQLITE_CREATE_VIEW"},
	{ActionDelete, "SQLITE_DELETE"}, {ActionDropIndex, "SQLITE_DROP_INDEX"}, {ActionDropTable, "SQLITE_DROP_TABLE"},
	{ActionDropTempIndex, "SQLITE_DROP_TEMP_INDEX"}, {ActionDropTempTable, "SQLITE_DROP_TEMP_TABLE"},
	{ActionDropTempTrigger, "SQLITE_DROP_TEMP_TRIGGER"}, {ActionDropTempView, "SQLITE_DROP_TEMP_VIEW"},
	{ActionDropTrigger, "SQLITE_DROP_TRIGGER"}, {ActionDropView, "SQLITE_DROP_VIEW"},
	{ActionInsert, "SQLITE_INSERT"}, {ActionPragma, "SQLITE_PRAGMA"}, {ActionRead, "SQLITE_READ"},
	{ActionSelect, "SQLITE_SELECT"}, {ActionTransaction, "SQLITE_TRANSACTION"}, {ActionUpdate, "SQLITE_UPDATE"},
	{ActionAttach, "SQLITE_ATTACH"}, {ActionDetach, "SQLITE_DETACH"}, {ActionAlterTable, "SQLITE_ALTER_TABLE"},
	{ActionReindex, "SQLITE_REINDEX"}, {ActionAnalyze, "SQLITE_ANALYZE"},
	{ActionCreateVtable, "SQLITE_CREATE_VTABLE"}, {ActionDropVtable, "SQLITE_DROP_VTABLE"},
	{ActionFunction, "SQLITE_FUNCTION"}, {ActionSavepoint, "SQLITE_SAVEPOINT"}, {ActionRecursive, "SQLITE_RECURSIVE"},
}

func authConstants() map[string]int {
	m := map[string]int{
		"SQLITE_OK": int(AuthAllow), "SQLITE_DENY": int(AuthDeny), "SQLITE_IGNORE": int(AuthIgnore),
		"SQLITE_LIMIT_LENGTH": int(LimitLength), "SQLITE_LIMIT_SQL_LENGTH": int(LimitSQLLength),
		"SQLITE_LIMIT_COLUMN": int(LimitColumn), "SQLITE_LIMIT_EXPR_DEPTH": int(LimitExprDepth),
		"SQLITE_LIMIT_COMPOUND_SELECT": int(LimitCompoundSelect), "SQLITE_LIMIT_VDBE_OP": int(LimitVDBEOp),
		"SQLITE_LIMIT_FUNCTION_ARG": int(LimitFunctionArg), "SQLITE_LIMIT_ATTACHED": int(LimitAttached),
		"SQLITE_LIMIT_LIKE_PATTERN_LENGTH": int(LimitLikePatternLength),
		"SQLITE_LIMIT_VARIABLE_NUMBER":     int(LimitVariableNumber),
		"SQLITE_LIMIT_TRIGGER_DEPTH":       int(LimitTriggerDepth), "SQLITE_LIMIT_WORKER_THREADS": int(LimitWorkerThreads),
		"SQLITE_LIMIT_PARSER_DEPTH": int(LimitParserDepth), "SQLITE_LIMIT_SCHEMA": int(LimitSchema),
		"SQLITE_LIMIT_TRIGGER_STEPS": int(LimitTriggerSteps),
	}
	for _, a := range allActions {
		m[a.c] = int(a.a)
	}
	return m
}

// denyFTS5Index denies the writes to the index of the FTS5 table f, which
// FTS5 makes as the transaction commits, at a SAVEPOINT, or as an
// autocommit write ends.
func denyFTS5Index(a AuthAction, arg3, arg4, schema, trigger string) (AuthResult, error) {
	if (arg3 == "f_data" || arg3 == "f_idx") && (a == ActionInsert || a == ActionUpdate || a == ActionDelete) {
		return AuthDeny, nil
	}
	return AuthAllow, nil
}

// The COMMIT of a transaction is the driver's, but what FTS5 writes as it
// commits is asked about: rules that deny those writes fail the COMMIT, as
// they fail the write alone, and as with SQLite alone. The COMMIT leaves
// nothing behind that a later write would use without asking.
func TestAuthorizerFTS5Commit(t *testing.T) {
	p := mPath(t)
	setup := fOpen(t, "file:"+p)
	mExec(t, setup, `CREATE VIRTUAL TABLE f USING fts5(body)`)
	setup.Close()
	db := fOpen(t, "file:"+p, WithAuthorizer(denyFTS5Index), WithDefensive())
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`INSERT INTO f VALUES ('alone')`); !isAuth(err) {
		t.Fatalf("a write alone: %v, want SQLITE_AUTH", err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	mExec(t, tx, `INSERT INTO f VALUES ('in a transaction')`)
	if err := tx.Commit(); !isAuth(err) {
		t.Fatalf("COMMIT: %v, want SQLITE_AUTH", err)
	}
	if _, err := db.Exec(`INSERT INTO f VALUES ('after')`); !isAuth(err) {
		t.Fatalf("a write after the COMMIT: %v, want SQLITE_AUTH", err)
	}
	if n := mCount(t, db, `SELECT count(*) FROM f`); n != 0 {
		t.Fatalf("%d rows, want 0", n)
	}
}

// A trigger on a table FTS5 writes as the transaction commits is held to
// the rules: the COMMIT that fires it fails when its body is denied, and
// the body does not run.
func TestAuthorizerTriggerAtCommit(t *testing.T) {
	p := mPath(t)
	setup := fOpen(t, "file:"+p)
	mExec(t, setup, `CREATE TABLE secrets(s); INSERT INTO secrets VALUES ('secret');
		CREATE TABLE copied(s);
		CREATE VIRTUAL TABLE f USING fts5(body);
		CREATE TRIGGER copy AFTER INSERT ON f_data BEGIN INSERT INTO copied SELECT s FROM secrets; END`)
	setup.Close()
	var mu sync.Mutex
	var told []string
	db := fOpen(t, "file:"+p, WithAuthorizer(func(a AuthAction, arg3, arg4, schema, trigger string) (AuthResult, error) {
		if arg3 == "secrets" || arg3 == "copied" {
			mu.Lock()
			told = append(told, arg3+" "+trigger)
			mu.Unlock()
			return AuthDeny, nil
		}
		return AuthAllow, nil
	}))
	db.SetMaxOpenConns(1)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	mExec(t, tx, `INSERT INTO f VALUES ('a')`)
	if err := tx.Commit(); !isAuth(err) {
		t.Fatalf("COMMIT: %v, want SQLITE_AUTH", err)
	}
	mu.Lock()
	if len(told) == 0 {
		t.Error("the body of the trigger was not asked about")
	}
	mu.Unlock()
	check := fOpen(t, "file:"+p)
	if n := mCount(t, check, `SELECT count(*) FROM copied`); n != 0 {
		t.Fatalf("the trigger copied %d rows", n)
	}
}

// A merged write runs as it would alone: when the rules deny what FTS5
// writes to its index, the SAVEPOINT that makes FTS5 write it in the batch
// fails, the write fails with SQLITE_AUTH and is undone, and the other
// writes of the batch commit.
func TestAuthorizerFTS5Merged(t *testing.T) {
	p := mPath(t)
	setup := fOpen(t, "file:"+p)
	mExec(t, setup, `CREATE VIRTUAL TABLE f USING fts5(body); CREATE TABLE t(x)`)
	setup.Close()
	db := fOpen(t, "file:"+p, WithAuthorizer(denyFTS5Index))
	db.SetMaxOpenConns(8)
	sc, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var wl *writeLock
	sc.Raw(func(dc any) error { wl = dc.(*conn).wl; return nil })
	sc.Close()
	commits0 := wl.stats.commits.Load()
	release := holdWrites(t, db)
	const n = 4
	errs := make(chan error, n)
	for i := range n {
		q := `INSERT INTO t VALUES (?)`
		if i%2 == 0 {
			q = `INSERT INTO f VALUES (?)`
		}
		go func() {
			_, err := db.Exec(q, i)
			if i%2 == 0 && !isAuth(err) {
				err = fmt.Errorf("a write of f: %v, want SQLITE_AUTH", err)
			} else if i%2 == 0 {
				err = nil
			}
			errs <- err
		}()
	}
	release(n)
	for range n {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if c := wl.stats.commits.Load() - commits0; c != 1 {
		t.Errorf("%d batch commits, want 1", c)
	}
	if got := mCount(t, db, `SELECT count(*) FROM t`); got != n/2 {
		t.Errorf("%d rows in t, want %d", got, n/2)
	}
	if got := mCount(t, db, `SELECT count(*) FROM f`); got != 0 {
		t.Errorf("%d rows in f, want 0", got)
	}
}

// A PRAGMA, ATTACH or temporary table the rules deny does not run, so the
// connection has not changed itself: it still merges.
func TestAuthorizerDeniedKeepsMerging(t *testing.T) {
	db := fOpen(t, "file:"+mPath(t), WithAuthorizer(func(a AuthAction, arg3, arg4, schema, trigger string) (AuthResult, error) {
		if a == ActionAttach || a == ActionPragma || a == ActionCreateTempTable {
			return AuthDeny, nil
		}
		return AuthAllow, nil
	}))
	db.SetMaxOpenConns(1)
	mExec(t, db, `CREATE TABLE t(x)`)
	private := func() bool {
		sc, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer sc.Close()
		var p bool
		sc.Raw(func(dc any) error { p = dc.(*conn).private(); return nil })
		return p
	}
	if private() {
		t.Fatal("a new connection does not merge")
	}
	other := filepath.Join(t.TempDir(), "other.db")
	for _, q := range []string{`ATTACH '` + other + `' AS o`, `PRAGMA user_version = 3`, `CREATE TEMP TABLE x(y)`} {
		if _, err := db.Exec(q); !isAuth(err) {
			t.Fatalf("%s: %v, want SQLITE_AUTH", q, err)
		}
		if private() {
			t.Errorf("after %s denied the connection no longer merges", q)
		}
	}
}

// The error of the authorizer in one call is not that of the next: SQLite
// may prepare a statement for another, be denied, and go on without it
// (PRAGMA table_list for a view, R*Tree with an auxiliary column as it
// connects). The next statement denied gets its own error.
func TestAuthorizerErrorOfOneCall(t *testing.T) {
	p := mPath(t)
	setup := fOpen(t, "file:"+p)
	mExec(t, setup, `CREATE TABLE t(x); CREATE TABLE hidden(x); CREATE VIEW v AS SELECT x FROM hidden;
		CREATE VIRTUAL TABLE rt USING rtree(id, x0, x1, +aux)`)
	setup.Close()
	errView := errors.New("from the view")
	errRtree := errors.New("from R*Tree")
	db := fOpen(t, "file:"+p, WithAuthorizer(func(a AuthAction, arg3, arg4, schema, trigger string) (AuthResult, error) {
		switch {
		case a == ActionRead && arg3 == "hidden":
			return AuthDeny, errView
		case a == ActionDelete && arg3 == "rt_node":
			return AuthDeny, errRtree
		case a == ActionPragma && arg3 == "table_info":
			return AuthDeny, nil
		}
		return AuthAllow, nil
	}))
	db.SetMaxOpenConns(1)
	st, err := db.Prepare(`SELECT name FROM pragma_table_info('t')`)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, q := range []string{`PRAGMA table_list`, `SELECT id FROM rt`} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		for rows.Next() {
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		_, err = st.Query()
		if !isAuth(err) || errors.Is(err, errView) || errors.Is(err, errRtree) {
			t.Errorf("after %s: %v, want SQLITE_AUTH of its own", q, err)
		}
	}
}

// On a replicated database, a PRAGMA the driver refuses does not make the
// next statement denied look refused too: it gets the authorizer's error.
func TestAuthorizerGuardOfOneCall(t *testing.T) {
	db := fOpen(t, "file:"+mPath(t), WithAuthorizer(func(a AuthAction, arg3, arg4, schema, trigger string) (AuthResult, error) {
		if a == ActionPragma && arg3 == "table_info" {
			panic("kaboom")
		}
		return AuthAllow, nil
	}))
	db.SetMaxOpenConns(1)
	sc, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var path string
	if err := sc.Raw(func(dc any) error {
		var err error
		path, _, err = replhook.Bind(dc)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	sc.Close()
	detach, err := replhook.AttachOpen(t.Context(), path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer detach()
	mExec(t, db, `CREATE TABLE t(x)`)
	st, err := db.Prepare(`SELECT name FROM pragma_table_info('t')`)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := db.Exec(`PRAGMA wal_checkpoint`); !errors.Is(err, csqlite.ErrGuarded) {
		t.Fatalf("PRAGMA wal_checkpoint: %v, want ErrGuarded", err)
	}
	if _, err := st.Query(); !isAuth(err) || errors.Is(err, csqlite.ErrGuarded) || !strings.Contains(err.Error(), "kaboom") {
		t.Errorf("the statement after: %v, want the panic of the authorizer", err)
	}
}

// An error or a panic of the authorizer on a function fails the statement
// with SQLITE_AUTH and that error, as on any other action. SQLite gives
// SQLITE_ERROR for a function it was told to deny.
func TestAuthorizerFunctionError(t *testing.T) {
	errNo := errors.New("not unicode")
	db := fOpen(t, ":memory:", WithAuthorizer(func(a AuthAction, arg3, arg4, schema, trigger string) (AuthResult, error) {
		switch {
		case a == ActionFunction && arg4 == "unicode":
			return AuthDeny, errNo
		case a == ActionFunction && arg4 == "hex":
			panic("kaboom")
		}
		return AuthAllow, nil
	}))
	if _, err := db.Exec(`SELECT unicode('A')`); !isAuth(err) || !errors.Is(err, errNo) {
		t.Errorf("an error: %v", err)
	}
	if _, err := db.Exec(`SELECT hex('A')`); !isAuth(err) || !strings.Contains(err.Error(), "kaboom") {
		t.Errorf("a panic: %v", err)
	}
}

// The mark of queuehook.Own ends with its call, also when database/sql
// fails the call on a later argument before it runs it: the next statement
// of the connection, in the pool or in a transaction, is asked about.
func TestOwnMarkEndsWithItsCall(t *testing.T) {
	db := fOpen(t, "file:"+mPath(t), WithAuthorizer(func(a AuthAction, arg3, arg4, schema, trigger string) (AuthResult, error) {
		if a == ActionRead && arg3 == "secrets" {
			return AuthDeny, nil
		}
		return AuthAllow, nil
	}))
	db.SetMaxOpenConns(1)
	mExec(t, db, `CREATE TABLE secrets(s); INSERT INTO secrets VALUES ('secret')`)
	if _, err := db.Exec(`SELECT ?1`, queuehook.Own{}, uint64(1<<63)); err == nil {
		t.Fatal("a uint64 past int64 was taken")
	}
	if rows, err := db.Query(`SELECT s FROM secrets`); !isAuth(err) {
		t.Errorf("the next statement: %v, want SQLITE_AUTH", err)
		if err == nil {
			rows.Close()
		}
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SELECT ?1`, queuehook.Own{}, uint64(1<<63)); err == nil {
		t.Fatal("a uint64 past int64 was taken")
	}
	if rows, err := tx.Query(`SELECT s FROM secrets`); !isAuth(err) {
		t.Errorf("the next statement of the transaction: %v, want SQLITE_AUTH", err)
		if err == nil {
			rows.Close()
		}
	}
}

// The driver prepares a statement that reads PRAGMA wal_autocheckpoint a
// second time (Conn.prepare), and so asks again. A denial gives the same
// error as with one prepare.
func TestAuthorizerWALAutocheckpointDenied(t *testing.T) {
	errNo := errors.New("no")
	db := fOpen(t, "file:"+mPath(t), WithAuthorizer(func(a AuthAction, arg3, arg4, schema, trigger string) (AuthResult, error) {
		if a == ActionPragma && arg3 == "wal_autocheckpoint" {
			return AuthDeny, errNo
		}
		return AuthAllow, nil
	}))
	if _, err := db.Query(`PRAGMA wal_autocheckpoint`); !isAuth(err) || !errors.Is(err, errNo) {
		t.Errorf("PRAGMA wal_autocheckpoint: %v", err)
	}
}

// SQLite asks the authorizer about a function call of a generated column
// only as the CREATE TABLE that holds it is prepared. It does not ask as it
// reads the schema of a table that exists (it sets the authorizer aside
// then), nor as a statement reads the column, nor as ALTER TABLE ... ADD
// COLUMN adds one. PRAGMA trusted_schema=OFF still refuses a function not
// marked Innocuous there, whatever the rules: SQLite then fails to read
// the schema, and every statement that uses a table of the database fails.
func TestAuthorizerGeneratedColumn(t *testing.T) {
	double := func(args []driver.Value) (driver.Value, error) { return args[0].(int64) * 2, nil }
	funcs := []Option{
		WithFunction("twice", 1, double, Deterministic),
		WithFunction("safe_twice", 1, double, Deterministic, Innocuous),
	}
	var mu sync.Mutex
	var asked []string
	noTwice := func(a AuthAction, arg3, arg4, schema, trigger string) (AuthResult, error) {
		if a == ActionFunction && (arg4 == "twice" || arg4 == "safe_twice") {
			mu.Lock()
			asked = append(asked, arg4)
			mu.Unlock()
			return AuthDeny, nil
		}
		return AuthAllow, nil
	}
	ruled := append(funcs, WithAuthorizer(noTwice))

	p := mPath(t)
	plain := fOpen(t, "file:"+p, funcs...)
	mExec(t, plain, `CREATE TABLE g(x INTEGER, y AS (twice(x)));
		CREATE TABLE k(x INTEGER, z AS (safe_twice(x)));
		INSERT INTO g(x) VALUES (21); INSERT INTO k(x) VALUES (21)`)
	db := fOpen(t, "file:"+p, ruled...)
	for _, q := range []string{`SELECT y FROM g`, `SELECT z FROM k`} {
		if got := fString(t, db, q); got != "42" {
			t.Errorf("%s under rules that deny the function: %q", q, got)
		}
	}
	if _, err := db.Exec(`INSERT INTO g(x) VALUES (1)`); err != nil {
		t.Errorf("a write of the table: %v", err)
	}
	// ALTER TABLE ... ADD COLUMN is not asked about it either.
	mExec(t, db, `ALTER TABLE k ADD COLUMN w AS (twice(x))`)
	if got := fString(t, db, `SELECT w FROM k WHERE x = 21`); got != "42" {
		t.Errorf("a column added under rules that deny its function: %q", got)
	}
	mu.Lock()
	if len(asked) != 0 {
		t.Errorf("the function calls of a table that exists asked about %q", asked)
	}
	mu.Unlock()
	for _, q := range []string{
		`CREATE TABLE h(x INTEGER, y AS (twice(x)))`,
		`CREATE TABLE h(x INTEGER, y AS (safe_twice(x)))`,
	} {
		if _, err := db.Exec(q); err == nil {
			t.Errorf("%s ran under rules that deny the function", q)
		}
	}

	untrusted := fOpen(t, "file:"+p+"?_pragma=trusted_schema(0)", ruled...)
	for _, q := range []string{`SELECT y FROM g`, `SELECT z FROM k`} {
		var s string
		if err := untrusted.QueryRow(q).Scan(&s); err == nil || !strings.Contains(err.Error(), "unsafe use of twice()") {
			t.Errorf("%s with trusted_schema=OFF and twice() not Innocuous in the schema: %q, %v", q, s, err)
		}
	}
	safe := filepath.Join(t.TempDir(), "safe.db")
	mExec(t, fOpen(t, "file:"+safe, funcs...), `CREATE TABLE k(x INTEGER, z AS (safe_twice(x)));
		INSERT INTO k(x) VALUES (21)`)
	if got := fString(t, fOpen(t, "file:"+safe+"?_pragma=trusted_schema(0)", ruled...), `SELECT z FROM k`); got != "42" {
		t.Errorf("a function marked Innocuous with trusted_schema=OFF: %q", got)
	}
}
