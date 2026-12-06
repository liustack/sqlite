// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package csqlite

import "testing"

// Work gives what a statement did since the last call, and starts the four
// counts over, but not the count of Reprepares, which the caches read.
func TestWork(t *testing.T) {
	c := open(t, ":memory:")
	if err := c.Exec("CREATE TABLE t(x); INSERT INTO t VALUES (3), (1), (2)"); err != nil {
		t.Fatal(err)
	}
	s, _, err := c.Prepare("SELECT x FROM t ORDER BY x")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Finalize()
	if err := c.Exec("CREATE TABLE u(x)"); err != nil {
		t.Fatal(err)
	}
	run := func() {
		for {
			row, err := s.Step()
			if err != nil {
				t.Fatal(err)
			}
			if !row {
				break
			}
		}
		if err := s.Reset(); err != nil {
			t.Fatal(err)
		}
	}
	run()
	w := s.Work()
	if w.FullScanSteps != 2 || w.Sorts != 1 || w.AutoIndexRows != 0 || w.VMSteps == 0 {
		t.Fatalf("first run: %+v", w)
	}
	if z := s.Work(); z != (Work{}) {
		t.Fatalf("not started over: %+v", z)
	}
	// The first run also counts the steps before SQLite found the schema
	// changed and prepared the statement again: the next two match.
	run()
	w2 := s.Work()
	run()
	if w3 := s.Work(); w3 != w2 || w2.VMSteps >= w.VMSteps || w2.FullScanSteps != 2 {
		t.Errorf("runs %+v, %+v and %+v", w, w2, w3)
	}
	if n := s.Reprepares(); n != 1 {
		t.Errorf("%d reprepares after Work, want 1", n)
	}
}

// BenchmarkWork is the cost of reading the four counts of a statement and
// its Reprepares, as TrackSQL does after each call.
func BenchmarkWork(b *testing.B) {
	c, err := Open(":memory:", OpenReadWrite|OpenCreate|OpenURI, "")
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	s, _, err := c.Prepare("SELECT 1")
	if err != nil {
		b.Fatal(err)
	}
	defer s.Finalize()
	for b.Loop() {
		s.Work()
		s.Reprepares()
	}
}
