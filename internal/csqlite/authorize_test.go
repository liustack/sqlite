// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package csqlite

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
)

// The authorizer is asked about what Prepare prepares, and about what
// PrepareOwn and Exec prepare only beneath the statement itself: not when
// SQLite prepares the statement again, but when it prepares one as it runs
// it (a pragma table runs its PRAGMA).
func TestAuthorizerOwnStatements(t *testing.T) {
	c := open(t, ":memory:")
	var seen []int
	if err := c.SetAuthorizer(func(op int, a, b, db, trigger string) (int, error) {
		seen = append(seen, op)
		return 0, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.Exec("CREATE TABLE t(x)"); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 0 {
		t.Fatalf("Exec asked %v", seen)
	}
	own, _, err := c.PrepareOwn("SELECT x FROM t")
	if err != nil {
		t.Fatal(err)
	}
	defer own.Finalize()
	user, _, err := c.Prepare("SELECT x FROM t")
	if err != nil {
		t.Fatal(err)
	}
	defer user.Finalize()
	if len(seen) == 0 {
		t.Fatal("Prepare asked nothing")
	}
	// A change of the schema: both are prepared again as they step.
	if err := c.Exec("ALTER TABLE t ADD COLUMN y"); err != nil {
		t.Fatal(err)
	}
	seen = nil
	if _, err := own.Step(); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 0 || own.Reprepares() == 0 {
		t.Fatalf("the own statement prepared again %d times asked %v", own.Reprepares(), seen)
	}
	if _, err := user.Step(); err != nil {
		t.Fatal(err)
	}
	if len(seen) == 0 || user.Reprepares() == 0 {
		t.Fatalf("the statement prepared again %d times asked %v", user.Reprepares(), seen)
	}

	const info = "SELECT name FROM pragma_table_info('t')"
	for _, own := range []bool{true, false} {
		prepare := c.Prepare
		if own {
			prepare = c.PrepareOwn
		}
		s, _, err := prepare(info)
		if err != nil {
			t.Fatal(err)
		}
		seen = nil
		row, err := s.Step()
		s.Finalize()
		if err != nil || !row {
			t.Fatalf("%s: %v, %v", info, row, err)
		}
		if !slices.Contains(seen, 19) { // SQLITE_PRAGMA
			t.Errorf("own %v: the PRAGMA the pragma table runs was not asked about: %v", own, seen)
		}
	}
}

// What a statement of PrepareOwn or Exec does itself is not asked about,
// its common table expressions included. What SQLite does beneath it is: a
// view it reads, a trigger it fires, what a virtual table prepares as it
// connects, and what SQLite prepares as the statement runs (FTS5 writes
// its index at COMMIT).
func TestAuthorizerBeneathOwn(t *testing.T) {
	// The tables are made on another connection: the one that makes a
	// virtual table has it connected already.
	path := filepath.Join(t.TempDir(), "t.db")
	if err := open(t, path).Exec(`CREATE TABLE t(x); CREATE TABLE secret(x); CREATE TABLE log(x);
		CREATE VIEW v AS SELECT x FROM secret;
		CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log SELECT x FROM secret; END;
		CREATE VIRTUAL TABLE f USING fts5(body);
		CREATE VIRTUAL TABLE rt USING rtree(id, x0, x1)`); err != nil {
		t.Fatal(err)
	}
	c := open(t, path)
	var asked []string
	if err := c.SetAuthorizer(func(op int, a, b, db, trigger string) (int, error) {
		asked = append(asked, a+" "+trigger)
		switch {
		case a == "secret",
			(op == 9 || op == 18 || op == 23) && (a == "f_data" || a == "f_idx" || a == "rt_node"): // DELETE, INSERT, UPDATE
			return 1, nil // SQLITE_DENY
		}
		return 0, nil
	}); err != nil {
		t.Fatal(err)
	}
	isAuth := func(err error) bool {
		var e *Error
		return errors.As(err, &e) && e.Code() == sqliteAuth
	}

	asked = nil
	s, _, err := c.PrepareOwn("WITH c(x) AS MATERIALIZED (SELECT x FROM t) SELECT x FROM c")
	if err != nil {
		t.Fatal(err)
	}
	s.Finalize()
	if len(asked) != 0 {
		t.Errorf("a common table expression of an own statement asked %q", asked)
	}
	for _, q := range []string{
		"SELECT x FROM v",            // the view reads secret
		"INSERT INTO t VALUES (1)",   // the trigger reads secret
		"SELECT id FROM rt",          // R*Tree prepares its writes as it connects
		"INSERT INTO f VALUES ('a')", // FTS5 writes its index as the statement ends
	} {
		asked = nil
		s, _, err := c.PrepareOwn(q)
		if err == nil {
			_, err = s.Step()
			s.Finalize()
		}
		if !isAuth(err) {
			t.Errorf("%s: %v, want SQLITE_AUTH", q, err)
		}
		if len(asked) == 0 {
			t.Errorf("%s asked nothing", q)
		}
	}

	// COMMIT, which the host runs with Exec, makes FTS5 write its index.
	if err := c.Exec("BEGIN"); err != nil {
		t.Fatal(err)
	}
	s, _, err = c.Prepare("INSERT INTO f VALUES ('b')")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Step(); err != nil {
		t.Fatal(err)
	}
	s.Finalize()
	if err := c.Exec("COMMIT"); !isAuth(err) {
		t.Errorf("COMMIT: %v, want SQLITE_AUTH", err)
	}
	if !c.AutoCommit() {
		if err := c.Exec("ROLLBACK"); err != nil {
			t.Fatal(err)
		}
	}
}

// SetAuthorizer expires the statements of the connection, as
// sqlite3_set_authorizer does: one prepared before is prepared again, and
// asked about, before it next runs, and one of the host's own prepared
// before stays its own, not asked about. SetLimit expires them too, so
// that the limit holds for them.
func TestSetAuthorizerExpires(t *testing.T) {
	c := open(t, ":memory:")
	if err := c.Exec("CREATE TABLE t(x)"); err != nil {
		t.Fatal(err)
	}
	user, _, err := c.Prepare("SELECT x FROM t")
	if err != nil {
		t.Fatal(err)
	}
	defer user.Finalize()
	own, _, err := c.PrepareOwn("SELECT x FROM t")
	if err != nil {
		t.Fatal(err)
	}
	defer own.Finalize()
	if err := c.SetAuthorizer(func(op int, a, b, db, trigger string) (int, error) {
		if op == 20 { // SQLITE_READ
			return 1, nil // SQLITE_DENY
		}
		return 0, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := user.Step(); err == nil {
		t.Error("a statement prepared before the authorizer ran without it")
	}
	if _, err := own.Step(); err != nil {
		t.Errorf("an own statement prepared before the authorizer: %v", err)
	}

	d := open(t, ":memory:")
	s, _, err := d.Prepare("SELECT 1 + 1")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Finalize()
	if err := d.SetLimit(1, 5); err != nil { // SQLITE_LIMIT_SQL_LENGTH
		t.Fatal(err)
	}
	if _, err := s.Step(); err == nil {
		t.Error("a statement prepared before a limit ran past it")
	}
}

// A connection whose authorizer is taken away (SetAuthorizer(nil)) runs as
// one that never had one: an own statement prepared under the authorizer
// does not leave it asked about, and an error of the authorizer that no
// call took (SQLite went on without what it denied) is not the error of a
// later step.
func TestAuthorizerRemoved(t *testing.T) {
	c := open(t, ":memory:")
	exec(t, c, "CREATE TABLE hidden(x); CREATE VIEW v AS SELECT x FROM hidden")
	errView := errors.New("from the view")
	if err := c.SetAuthorizer(func(op int, a, b, db, trigger string) (int, error) {
		if op == 20 && a == "hidden" { // SQLITE_READ
			return 1, errView // SQLITE_DENY
		}
		return 0, nil
	}); err != nil {
		t.Fatal(err)
	}
	own, _, err := c.PrepareOwn("SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	defer own.Finalize()
	overflow, _, err := c.Prepare("SELECT abs(-9223372036854775808)")
	if err != nil {
		t.Fatal(err)
	}
	defer overflow.Finalize()
	// SQLite prepares the view for PRAGMA table_list, is denied, and goes
	// on without its columns.
	list, _, err := c.Prepare("PRAGMA table_list")
	if err != nil {
		t.Fatal(err)
	}
	list.Finalize()
	if err := c.SetAuthorizer(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := own.Step(); err != nil {
		t.Errorf("an own statement prepared under the authorizer: %v", err)
	}
	if _, err := overflow.Step(); err == nil || errors.Is(err, errView) {
		t.Errorf("a step that fails without an authorizer: %v, want SQLite's own error", err)
	}
	s, _, err := c.Prepare("SELECT x FROM v")
	if err != nil {
		t.Fatalf("a read of the view with no authorizer: %v", err)
	}
	defer s.Finalize()
	if _, err := s.Step(); err != nil {
		t.Errorf("a read of the view with no authorizer: %v", err)
	}
}

// A statement prepared before the connection had an authorizer steps as one
// prepared under it (SetAuthorizer): an error of the authorizer that no call
// took (SQLite went on without what it denied) is not the error of its step.
func TestAuthorizerSetAfterPrepare(t *testing.T) {
	c := open(t, ":memory:")
	exec(t, c, "CREATE TABLE t(x); CREATE TABLE hidden(x); CREATE VIEW v AS SELECT x FROM hidden")
	s, _, err := c.Prepare("SELECT x FROM t")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Finalize()
	errView := errors.New("from the view")
	if err := c.SetAuthorizer(func(op int, a, b, db, trigger string) (int, error) {
		switch {
		case op == 20 && a == "hidden": // SQLITE_READ
			return 1, errView // SQLITE_DENY
		case op == 20 && a == "t":
			return 1, nil
		}
		return 0, nil
	}); err != nil {
		t.Fatal(err)
	}
	// SQLite prepares the view for PRAGMA table_list, is denied, and goes
	// on without its columns.
	list, _, err := c.Prepare("PRAGMA table_list")
	if err != nil {
		t.Fatal(err)
	}
	list.Finalize()
	_, err = s.Step()
	var e *Error
	if !errors.As(err, &e) || e.Code() != sqliteAuth || errors.Is(err, errView) {
		t.Errorf("the step of a statement prepared before the authorizer: %v, want SQLITE_AUTH of its own", err)
	}
}
