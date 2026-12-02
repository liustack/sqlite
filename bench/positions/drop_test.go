// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package positions

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDropPages(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "bin")
	// Just written: its pages are dirty and in memory.
	if err := os.WriteFile(f, make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "linux" {
		if DropPages(f) == nil {
			t.Fatal("DropPages off linux did not say it cannot")
		}
		return
	}
	skipWherePagesStay(t, dir)
	if _, err := os.ReadFile(f); err != nil {
		t.Fatal(err)
	}
	n, total, err := Resident(f)
	if err != nil || total != (1<<20+os.Getpagesize()-1)/os.Getpagesize() {
		t.Fatalf("Resident = %d of %d, %v", n, total, err)
	}
	if n == 0 {
		t.Log("the file was not in memory after reading it: the test says less on this machine")
	}
	if err := DropPages(f); err != nil {
		t.Fatalf("DropPages: %v", err)
	}
	if n, _, _ := Resident(f); n != 0 {
		t.Fatalf("%d pages still in memory", n)
	}
	if err := DropPages(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("DropPages of a missing file did not fail")
	}
}

// A file whose pages are locked in memory cannot be dropped, and DropPages
// says so instead of reporting fresh pages. (Linux 7.3 drops pages that are
// only mapped, so the test locks them.)
func TestDropPagesFailsWhenAPageStays(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	testDropPagesLocked(t)
}

// A page that stays after the first advice and goes at a later one is
// dropped. One that never goes fails after the last try, and an error of the
// advice or of mincore stops at once.
func TestUntilDroppedAsksAgain(t *testing.T) {
	left := []int{1, 1, 0}
	advised := 0
	advise := func() error { advised++; return nil }
	resident := func() (int, int, error) { n := left[0]; left = left[1:]; return n, 10, nil }
	if err := untilDropped("bin", 5, 0, advise, resident); err != nil || advised != 3 {
		t.Fatalf("err %v after %d advices", err, advised)
	}
	advised = 0
	err := untilDropped("bin", 3, 0, advise, func() (int, int, error) { return 2, 10, nil })
	if err == nil || advised != 3 || !strings.Contains(err.Error(), "2 of its 10 pages") {
		t.Fatalf("err %v after %d advices", err, advised)
	}
	advised = 0
	boom := errors.New("boom")
	if err := untilDropped("bin", 3, 0, advise, func() (int, int, error) { return 0, 0, boom }); err != boom || advised != 1 {
		t.Fatalf("err %v after %d advices", err, advised)
	}
	if err := untilDropped("bin", 3, 0, func() error { return boom }, resident); err != boom {
		t.Fatalf("err %v", err)
	}
}
