// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replica

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/liustack/sqlite"
	"github.com/liustack/sqlite/internal/replhook"
)

// reported is what sqlite.Stats says of the file path, nil when it does not
// list it.
func reported(t *testing.T, path string) *sqlite.FileStats {
	t.Helper()
	want, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range sqlite.Stats().Files {
		if fi, err := os.Stat(f.Path); err == nil && os.SameFile(fi, want) {
			return &f
		}
	}
	return nil
}

// sqlite.Stats tells how replication of a file stands while it is
// replicated, as Status does, and has no Replica for a file that is not.
func TestReportReplica(t *testing.T) {
	dir := t.TempDir()
	name, plain := filepath.Join(dir, "app.db"), filepath.Join(dir, "plain.db")
	r := newReplica(t, name, testConfig(t))
	db := openDB(t, name)
	run(t, db, `CREATE TABLE t (x)`, `INSERT INTO t VALUES (1)`)
	syncNow(t, r)
	other := openDB(t, plain)
	run(t, other, `CREATE TABLE t (x)`)

	f := reported(t, name)
	if f == nil || f.Replica == nil {
		t.Fatalf("sqlite.Stats of a replicated file: %+v", f)
	}
	s := r.Status()
	if got := *f.Replica; got.LatestTXID != s.Latest.TXID || got.LatestTXID == 0 || !got.LatestTime.Equal(s.Latest.Time) ||
		got.LatestTime.IsZero() || got.LagTime != 0 || got.PendingBytes != s.Pending || got.Error != "" {
		t.Fatalf("Replica %+v, Status %+v", got, s)
	}
	if f := reported(t, plain); f == nil || f.Replica != nil {
		t.Fatalf("sqlite.Stats of a file that is not replicated: %+v", f)
	}

	// Once replication ends, the file the program still has open is not
	// replicated any more.
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if f := reported(t, name); f == nil || f.Replica != nil {
		t.Fatalf("sqlite.Stats after Close: %+v", f)
	}
}

// A New that fails once it attached the file lets go of all it took: the
// next New of the file works.
func TestReportNewFails(t *testing.T) {
	name := filepath.Join(t.TempDir(), "app.db")
	cfg := testConfig(t)
	set := replhook.SetStats
	replhook.SetStats = func(string, func() replhook.Stats) error { return errors.New("no stats") }
	_, err := New(t.Context(), name, cfg)
	replhook.SetStats = set
	if err == nil {
		t.Fatal("New with no stats: no error")
	}
	r, err := New(t.Context(), name, cfg)
	if err != nil {
		t.Fatalf("New after a New that failed: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}
