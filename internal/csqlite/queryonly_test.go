// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package csqlite

import (
	"errors"
	"testing"
)

// SetQueryOnly does what PRAGMA query_only does, to statements prepared
// before it too, and SQLite does not prepare them again: it reads the flag
// as a statement starts to write.
func TestSetQueryOnly(t *testing.T) {
	c, err := openRaw(t, ":memory:", OpenReadWrite|OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Exec("CREATE TABLE t(x)"); err != nil {
		t.Fatal(err)
	}
	ins, _, err := c.Prepare("INSERT INTO t VALUES (1)")
	if err != nil {
		t.Fatal(err)
	}
	defer ins.Finalize()
	sel, _, err := c.Prepare("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	defer sel.Finalize()
	pragma := func() int64 {
		t.Helper()
		s, _, err := c.Prepare("PRAGMA query_only")
		if err != nil {
			t.Fatal(err)
		}
		defer s.Finalize()
		if row, err := s.Step(); err != nil || !row {
			t.Fatalf("PRAGMA query_only: %v, %v", row, err)
		}
		return s.ColumnInt64(0)
	}
	rows := func() int64 {
		t.Helper()
		defer sel.Reset()
		if row, err := sel.Step(); err != nil || !row {
			t.Fatalf("count: %v, %v", row, err)
		}
		return sel.ColumnInt64(0)
	}

	if was, err := c.SetQueryOnly(true); was || err != nil {
		t.Fatalf("SetQueryOnly(true) on a new connection: %v, %v", was, err)
	}
	if on, err := c.QueryOnly(); !on || err != nil || pragma() != 1 {
		t.Fatalf("after SetQueryOnly(true): QueryOnly %v, %v, PRAGMA %d", on, err, pragma())
	}
	_, err = ins.Step()
	ins.Reset()
	var e *Error
	if !errors.As(err, &e) || e.Code() != 8 { // SQLITE_READONLY
		t.Fatalf("a write with query_only on: %v, want SQLITE_READONLY", err)
	}
	if n := rows(); n != 0 {
		t.Fatalf("%d rows written with query_only on", n)
	}
	if was, err := c.SetQueryOnly(false); !was || err != nil {
		t.Fatalf("SetQueryOnly(false): %v, %v", was, err)
	}
	if on, err := c.QueryOnly(); on || err != nil || pragma() != 0 {
		t.Fatalf("after SetQueryOnly(false): QueryOnly %v, %v, PRAGMA %d", on, err, pragma())
	}
	if _, err := ins.Step(); err != nil {
		t.Fatalf("a write with query_only off: %v", err)
	}
	ins.Reset()
	if n := rows(); n != 1 {
		t.Fatalf("%d rows, want 1", n)
	}
	if ins.Reprepares() != 0 || sel.Reprepares() != 0 {
		t.Errorf("SQLite prepared the statements again: %d, %d times", ins.Reprepares(), sel.Reprepares())
	}

	// The PRAGMA sets the same flag.
	if err := c.Exec("PRAGMA query_only=1"); err != nil {
		t.Fatal(err)
	}
	if on, err := c.QueryOnly(); !on || err != nil {
		t.Fatalf("QueryOnly after PRAGMA query_only=1: %v, %v", on, err)
	}
}

// A PRAGMA codes the value it reads as SQLite prepares it: one prepared
// before SetQueryOnly and run after it reads the flag as it is then, as
// after PRAGMA query_only.
func TestSetQueryOnlyPreparedPragma(t *testing.T) {
	c, err := openRaw(t, ":memory:", OpenReadWrite|OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, on := range []bool{true, false} {
		s, _, err := c.Prepare("PRAGMA query_only")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.SetQueryOnly(on); err != nil {
			t.Fatal(err)
		}
		row, err := s.Step()
		if err != nil || !row {
			t.Fatalf("PRAGMA query_only: %v, %v", row, err)
		}
		if got := s.ColumnInt64(0) != 0; got != on {
			t.Errorf("PRAGMA query_only prepared before SetQueryOnly(%v) reads %v", on, got)
		}
		s.Finalize()
	}
}
