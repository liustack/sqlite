// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package csqlite

import (
	"slices"
	"testing"
)

// The authorizer is asked about what Prepare prepares, not about what
// PrepareOwn and Exec prepare, also when SQLite prepares a statement again,
// or prepares one as it runs another (a pragma table runs its PRAGMA).
func TestAuthorizerOwnStatements(t *testing.T) {
	c := open(t, ":memory:")
	var seen []int
	c.SetAuthorizer(func(op int, a, b, db, trigger string) (int, error) {
		seen = append(seen, op)
		return 0, nil
	})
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
		if asked := slices.Contains(seen, 19); asked == own { // SQLITE_PRAGMA
			t.Errorf("own %v: the PRAGMA the pragma table runs asked %v", own, seen)
		}
	}
}
