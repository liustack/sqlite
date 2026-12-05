// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// readOnlyRules are the rules of an agent that only reads: SELECT, the
// columns it reads, functions and recursive queries, and the read of PRAGMA
// data_version with no argument, which FTS5 runs as it evaluates MATCH.
// Everything else is denied: writes, ATTACH, DETACH and every other PRAGMA.
func readOnlyRules(a AuthAction, arg3, arg4, schema, trigger string) (AuthResult, error) {
	switch a {
	case ActionSelect, ActionRead, ActionFunction, ActionRecursive:
		return AuthAllow, nil
	case ActionPragma:
		if strings.EqualFold(arg3, "data_version") && arg4 == "" {
			return AuthAllow, nil
		}
	}
	return AuthDeny, nil
}

// The case of issue #4: the program attaches a second file to each
// connection, and then the agent gets the connection under rules that deny
// ATTACH, DETACH, writes and PRAGMAs. The ATTACH of the init is not asked
// about, the agent reads both databases and searches with MATCH, and its
// own ATTACH, DETACH, writes and PRAGMAs fail. The limits and defensive
// mode also hold only after the init: LimitAttached 0 lets the init attach.
func TestInitAttachThenRules(t *testing.T) {
	dir := t.TempDir()
	mainPath, auxPath := filepath.Join(dir, "main.db"), filepath.Join(dir, "aux.db")
	writer := fOpen(t, "file:"+mainPath)
	mExec(t, writer, `CREATE TABLE notes(id INTEGER PRIMARY KEY, body TEXT);
		CREATE VIRTUAL TABLE search USING fts5(body);
		INSERT INTO notes(body) VALUES ('alpha beta'), ('gamma');
		INSERT INTO search(body) VALUES ('alpha beta'), ('gamma')`)
	aux := fOpen(t, "file:"+auxPath)
	mExec(t, aux, `CREATE TABLE people(name TEXT); INSERT INTO people VALUES ('ann'), ('bo')`)

	var inits atomic.Int64
	init := WithInit(func(ctx context.Context, c driver.ExecerContext) error {
		inits.Add(1)
		_, err := c.ExecContext(ctx, `ATTACH ? AS aux`, []driver.NamedValue{{Ordinal: 1, Value: auxPath}})
		return err
	})
	agent := fOpen(t, "file:"+mainPath, init, WithAuthorizer(readOnlyRules), WithLimit(LimitAttached, 0), WithDefensive())
	agent.SetMaxOpenConns(2)

	if got := fString(t, agent, `SELECT group_concat(body, '|') FROM main.notes`); got != "alpha beta|gamma" {
		t.Errorf("main.notes: %q", got)
	}
	if got := fString(t, agent, `SELECT group_concat(name, '|') FROM aux.people`); got != "ann|bo" {
		t.Errorf("aux.people: %q", got)
	}
	if got := fString(t, agent, `SELECT group_concat(n.body || '/' || p.name, '|') FROM notes n JOIN people p ON n.id = 1`); got != "alpha beta/ann|alpha beta/bo" {
		t.Errorf("a join of both: %q", got)
	}
	if got := fString(t, agent, `SELECT body FROM search WHERE search MATCH 'alpha'`); got != "alpha beta" {
		t.Errorf("MATCH: %q", got)
	}

	other := filepath.Join(dir, "other.db")
	for _, q := range []string{
		`ATTACH '` + other + `' AS o`,
		`DETACH aux`,
		`INSERT INTO notes(body) VALUES ('x')`,
		`UPDATE aux.people SET name = 'x'`,
		`DELETE FROM notes`,
		`INSERT INTO search(body) VALUES ('x')`,
		`CREATE TABLE t(x)`,
		`PRAGMA user_version`,
		`PRAGMA user_version = 3`,
		`PRAGMA data_version = 1`,
		`PRAGMA writable_schema = ON`,
	} {
		if _, err := agent.Exec(q); !isAuth(err) {
			t.Errorf("%s: %v, want SQLITE_AUTH", q, err)
		}
	}
	// The ATTACH of a parameter, which SQLite does not tell the
	// authorizer the name of.
	if _, err := agent.Exec(`ATTACH ? AS o`, other); !isAuth(err) {
		t.Errorf("ATTACH ?: %v, want SQLITE_AUTH", err)
	}
	if n := mCount(t, writer, `SELECT count(*) FROM notes`); n != 2 {
		t.Errorf("%d notes, want 2", n)
	}

	// Every connection of the pool got the init, and kept aux.
	ctx := t.Context()
	c1, err := agent.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	c2, err := agent.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	for _, c := range []*sql.Conn{c1, c2} {
		var n int
		if err := c.QueryRowContext(ctx, `SELECT count(*) FROM aux.people`).Scan(&n); err != nil || n != 2 {
			t.Errorf("aux.people on a connection: %d, %v", n, err)
		}
	}
	if n := inits.Load(); n != 2 {
		t.Errorf("the init ran %d times for 2 connections", n)
	}
}

// The init runs once on each new connection, and not again when
// database/sql takes a connection from its pool.
func TestInitOncePerConnection(t *testing.T) {
	var inits atomic.Int64
	db := fOpen(t, "file:"+mPath(t), WithInit(func(ctx context.Context, c driver.ExecerContext) error {
		inits.Add(1)
		return nil
	}))
	db.SetMaxOpenConns(3)
	db.SetMaxIdleConns(3)
	ctx := t.Context()
	var conns []*sql.Conn
	for range 3 {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	if n := inits.Load(); n != 3 {
		t.Fatalf("the init ran %d times for 3 connections", n)
	}
	for _, c := range conns {
		c.Close()
	}
	for range 20 {
		mExec(t, db, `SELECT 1`)
	}
	if n := inits.Load(); n != 3 {
		t.Errorf("the init ran %d times, want 3 as the pool keeps its connections", n)
	}
}

var errInit = errors.New("init failed")

// An error of the init fails the open of the connection with that error,
// and leaves nothing held: the write lock it took is given back, so the
// program writes on.
func TestInitErrorFailsOpen(t *testing.T) {
	p := mPath(t)
	plain := fOpen(t, "file:"+p)
	mExec(t, plain, `CREATE TABLE t(x)`)
	var runs atomic.Int64
	failing := WithInit(func(ctx context.Context, c driver.ExecerContext) error {
		runs.Add(1)
		if _, err := c.ExecContext(ctx, `BEGIN IMMEDIATE; INSERT INTO t VALUES (1)`, nil); err != nil {
			return err
		}
		return errInit
	})
	db := fOpen(t, "file:"+p, failing)
	if _, err := db.Exec(`SELECT 1`); !errors.Is(err, errInit) {
		t.Fatalf("an open whose init failed: %v, want %v", err, errInit)
	}
	if _, err := Open("file:"+p, failing); !errors.Is(err, errInit) {
		t.Fatalf("Open: %v, want %v", err, errInit)
	}
	if runs.Load() == 0 {
		t.Fatal("the init never ran")
	}
	mExec(t, plain, `INSERT INTO t VALUES (2)`)
	if got := fString(t, plain, `SELECT group_concat(x) FROM t`); got != "2" {
		t.Errorf("rows %q: the write of the failed init stayed", got)
	}
}

// An init that leaves a transaction open fails the open: the rules would
// hold from the middle of the transaction.
func TestInitLeavesTransaction(t *testing.T) {
	db := fOpen(t, "file:"+mPath(t), WithInit(func(ctx context.Context, c driver.ExecerContext) error {
		_, err := c.ExecContext(ctx, `BEGIN`, nil)
		return err
	}))
	if _, err := db.Exec(`SELECT 1`); err == nil || !strings.Contains(err.Error(), "transaction") {
		t.Fatalf("an init that left a transaction open: %v", err)
	}
}

// The conn the init gets runs nothing once the init returned: a statement
// of it after that would run as the program's own under the rules.
func TestInitConnEnds(t *testing.T) {
	var kept driver.ExecerContext
	db := fOpen(t, "file:"+mPath(t), WithInit(func(ctx context.Context, c driver.ExecerContext) error {
		kept = c
		return nil
	}), WithAuthorizer(readOnlyRules))
	mExec(t, db, `SELECT 1`)
	if _, err := kept.ExecContext(t.Context(), `CREATE TABLE t(x)`, nil); err == nil {
		t.Fatal("the conn of the init ran a statement after the init")
	}
}

// The init takes Go values as database/sql would: an int, a time.
func TestInitArguments(t *testing.T) {
	p := mPath(t)
	plain := fOpen(t, "file:"+p)
	mExec(t, plain, `CREATE TABLE t(x)`)
	db := fOpen(t, "file:"+p, WithInit(func(ctx context.Context, c driver.ExecerContext) error {
		_, err := c.ExecContext(ctx, `INSERT INTO t VALUES (?)`, []driver.NamedValue{{Ordinal: 1, Value: 7}})
		return err
	}))
	mExec(t, db, `SELECT 1`)
	if got := fString(t, plain, `SELECT group_concat(x) FROM t`); got != "7" {
		t.Errorf("rows %q", got)
	}
}

// A connector has one init at most, and a nil one is refused.
func TestInitOnce(t *testing.T) {
	resetRegistry(t)
	none := func(context.Context, driver.ExecerContext) error { return nil }
	if _, err := NewConnector(":memory:", WithInit(none), WithInit(none)); err == nil {
		t.Error("two inits accepted")
	}
	if _, err := NewConnector(":memory:", WithInit(nil)); err == nil {
		t.Error("a nil init accepted")
	}
	Register(WithInit(none))
	if _, err := NewConnector(":memory:", WithInit(none)); err == nil {
		t.Error("an init beside a registered one accepted")
	}
}

// Group commit and an init. A connector with an init has a key of its own.
// An init that changes its connection (ATTACH, a PRAGMA that sets
// something) leaves it out of group commit by the rule of every
// connection that changed itself, and one that only writes leaves it in.
// While the init runs, the connection merges nothing: a batch of other
// callers would run on it before its rules hold.
func TestInitGroupCommit(t *testing.T) {
	p := mPath(t)
	other := filepath.Join(t.TempDir(), "other.db")
	plain := fOpen(t, "file:"+p)
	mExec(t, plain, `CREATE TABLE t(x); CREATE TABLE h(x)`)
	key := func(db *sql.DB) (k string, private bool) {
		c, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.Raw(func(dc any) error {
			k, private = dc.(*conn).key, dc.(*conn).private()
			return nil
		})
		return k, private
	}
	var mu sync.Mutex
	var alone []bool
	inits := map[string]string{
		"attach": `ATTACH '` + other + `' AS o`,
		"pragma": `PRAGMA foreign_keys = ON`,
		"write":  `INSERT INTO h VALUES (1)`,
	}
	plainKey, _ := key(plain)
	for name, q := range inits {
		db := fOpen(t, "file:"+p, WithInit(func(ctx context.Context, c driver.ExecerContext) error {
			var private bool
			mu.Lock()
			defer mu.Unlock()
			_, err := c.ExecContext(ctx, q, nil)
			// The conn behind the init's own is the connection.
			private = c.(*initConn).c.private()
			alone = append(alone, private)
			return err
		}))
		k, private := key(db)
		if k == plainKey {
			t.Errorf("%s: the connector shares its key with one without an init", name)
		}
		if want := name != "write"; private != want {
			t.Errorf("%s: private %v after the init, want %v", name, private, want)
		}
	}
	for i, a := range alone {
		if !a {
			t.Errorf("init %d: the connection could merge while its init ran", i)
		}
	}

	// The writes of a connector whose init only wrote merge with each
	// other.
	db := fOpen(t, "file:"+p, WithInit(func(ctx context.Context, c driver.ExecerContext) error {
		_, err := c.ExecContext(ctx, inits["write"], nil)
		return err
	}))
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(8)
	sc, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var wl *writeLock
	sc.Raw(func(dc any) error { wl = dc.(*conn).wl; return nil })
	sc.Close()
	// Open the connections first, so that their inits are not in the
	// queue below.
	var conns []*sql.Conn
	for range 6 {
		c, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	for _, c := range conns {
		c.Close()
	}
	commits0, merged0 := wl.stats.commits.Load(), wl.stats.merged.Load()
	const writers = 4
	release := holdWrites(t, db)
	errs := make(chan error, writers)
	for range writers {
		go func() {
			_, err := db.Exec(`INSERT INTO t VALUES (1)`)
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
}

// The statements FTS5 and R*Tree prepare and keep while the init uses their
// tables are prepared again under the rules and the limits once they hold,
// as sqlite3_set_authorizer has SQLite do: a connection whose init used the
// tables is held to the rules as one whose init touched nothing.
func TestInitKeptStatementsMeetRules(t *testing.T) {
	p := mPath(t)
	plain := fOpen(t, "file:"+p)
	mExec(t, plain, `CREATE VIRTUAL TABLE search USING fts5(body);
		INSERT INTO search(body) VALUES ('alpha beta'), ('gamma');
		CREATE VIRTUAL TABLE rt USING rtree(id, x0, x1);
		INSERT INTO rt VALUES (1, 0, 1)`)
	used := WithInit(func(ctx context.Context, c driver.ExecerContext) error {
		for _, q := range []string{
			`SELECT body FROM search WHERE search MATCH 'alpha'`,
			`INSERT INTO search(body) VALUES ('delta')`,
			`SELECT id FROM rt WHERE x0 < 1`,
			`INSERT INTO rt(x0, x1) VALUES (1, 2)`,
		} {
			if _, err := c.ExecContext(ctx, q, nil); err != nil {
				return err
			}
		}
		return nil
	})
	untouched := WithInit(func(context.Context, driver.ExecerContext) error { return nil })

	// No PRAGMA, and no write of a shadow table: a MATCH runs PRAGMA
	// data_version, a write of FTS5 or R*Tree writes its shadow tables.
	rules := func(a AuthAction, arg3, arg4, schema, trigger string) (AuthResult, error) {
		switch a {
		case ActionPragma:
			return AuthDeny, nil
		case ActionInsert, ActionUpdate, ActionDelete:
			if arg3 != "search" && arg3 != "rt" {
				return AuthDeny, nil
			}
		}
		return AuthAllow, nil
	}
	for _, q := range []string{
		`SELECT body FROM search WHERE search MATCH 'alpha'`,
		`INSERT INTO search(body) VALUES ('epsilon')`,
		`INSERT INTO rt(x0, x1) VALUES (2, 3)`,
	} {
		for name, init := range map[string]Option{"untouched": untouched, "used": used} {
			db := fOpen(t, "file:"+p, init, WithAuthorizer(rules))
			db.SetMaxOpenConns(1)
			var err error
			if strings.HasPrefix(q, "SELECT") {
				var s string
				err = db.QueryRow(q).Scan(&s)
			} else {
				_, err = db.Exec(q)
			}
			if !isAuth(err) {
				t.Errorf("init %s, rules: %s: %v, want SQLITE_AUTH", name, q, err)
			}
		}
	}

	// A limit on the length of SQL that a write of R*Tree passes and the
	// SQL R*Tree prepares for its shadow tables does not.
	const write = `INSERT INTO rt(x0, x1) VALUES (5, 6)`
	for name, init := range map[string]Option{"untouched": untouched, "used": used} {
		db := fOpen(t, "file:"+p, init, WithLimit(LimitSQLLength, len(write)))
		db.SetMaxOpenConns(1)
		if _, err := db.Exec(write); err == nil {
			t.Errorf("init %s, limit: %s ran", name, write)
		}
	}
}

// The driver's own statements that the init made it keep (the BEGIN and
// COMMIT of a write) stay its own once the rules hold: SQLite prepares
// them again then, and the rules are not asked about them.
func TestInitOwnStatementsStayOwn(t *testing.T) {
	p := mPath(t)
	plain := fOpen(t, "file:"+p)
	mExec(t, plain, `CREATE TABLE t(x)`)
	noTransactions := func(a AuthAction, arg3, arg4, schema, trigger string) (AuthResult, error) {
		if a == ActionTransaction || a == ActionSavepoint {
			return AuthDeny, nil
		}
		return AuthAllow, nil
	}
	db := fOpen(t, "file:"+p, WithInit(func(ctx context.Context, c driver.ExecerContext) error {
		_, err := c.ExecContext(ctx, `INSERT INTO t VALUES (1)`, nil)
		return err
	}), WithAuthorizer(noTransactions))
	db.SetMaxOpenConns(1)
	mExec(t, db, `INSERT INTO t VALUES (2)`)
	if _, err := db.Exec(`BEGIN`); !isAuth(err) {
		t.Errorf("BEGIN of the program: %v, want SQLITE_AUTH", err)
	}
	if got := fString(t, plain, `SELECT group_concat(x) FROM t`); got != "1,2" {
		t.Errorf("rows %q", got)
	}
}

// A panic of the init ends its conn as a return does: the conn the program
// kept runs nothing on the connection the panic closed.
func TestInitPanicEndsConn(t *testing.T) {
	var kept driver.ExecerContext
	c, err := NewConnector("file:"+mPath(t), WithInit(func(ctx context.Context, c driver.ExecerContext) error {
		kept = c
		panic("init panics")
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	func() {
		defer func() {
			if r := recover(); r != "init panics" {
				t.Fatalf("recovered %v, want the panic of the init", r)
			}
		}()
		c.Connect(t.Context())
	}()
	if _, err := kept.ExecContext(t.Context(), `SELECT 1`, nil); !errors.Is(err, errInitDone) {
		t.Fatalf("the kept conn of an init that panicked: %v, want %v", err, errInitDone)
	}
}
