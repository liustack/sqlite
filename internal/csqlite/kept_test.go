// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package csqlite

import "testing"

// Kept is of the last step: a failure SQLite keeps (ON CONFLICT FAIL) is
// not the answer for a later run that fails otherwise, nor for one that
// stops at a row, also after the reset.
func TestKeptOfLastStep(t *testing.T) {
	c := open(t, ":memory:")
	exec(t, c, "CREATE TABLE t(x INTEGER UNIQUE) STRICT")
	s, _, err := c.Prepare("INSERT OR FAIL INTO t SELECT value FROM json_each(?) RETURNING x")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Finalize()
	run := func(rows string) (bool, error) {
		t.Helper()
		if err := s.BindText(1, rows); err != nil {
			t.Fatal(err)
		}
		row, err := s.Step()
		s.Reset()
		return row, err
	}
	if _, err := run("[1,1]"); err == nil || !s.Kept() {
		t.Fatalf("a step that failed of ON CONFLICT FAIL: %v, kept %v", err, s.Kept())
	}
	// A STRICT table refuses the text after the row before it: SQLite
	// undoes the statement (ON CONFLICT ABORT).
	if _, err := run(`[2,"x"]`); err == nil || s.Kept() {
		t.Fatalf("a step that failed of a type: %v, kept %v", err, s.Kept())
	}
	if _, err := run("[3,3]"); err == nil || !s.Kept() {
		t.Fatalf("a step that failed of ON CONFLICT FAIL: %v, kept %v", err, s.Kept())
	}
	if row, err := run("[4]"); !row || err != nil || s.Kept() {
		t.Fatalf("a step that stopped at a row: %v %v, kept %v", row, err, s.Kept())
	}
}
