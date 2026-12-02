// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package capture

import (
	"database/sql"
	"encoding/binary"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// userVersionOf reads the user_version of the file at name, from its header
// (bytes 60 to 63), without opening it: what the checkpoints copied.
func userVersionOf(t *testing.T, name string) uint32 {
	t.Helper()
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := make([]byte, 64)
	if _, err := f.ReadAt(h, 0); err != nil {
		t.Fatal(err)
	}
	return binary.BigEndian.Uint32(h[60:64])
}

// A PRAGMA of the DSN that writes the file (user_version) is a commit of the
// replicated database: it is staged, and the file itself does not have it
// until a checkpoint of the capturer copies it.
func TestStageDSNPragma(t *testing.T) {
	name := filepath.Join(t.TempDir(), "x.db")
	c := open(t, name, testOptions(t))
	db := openApp(t, name)
	run(t, db, "CREATE TABLE t(x)", "INSERT INTO t VALUES (1)")
	step(t, c)
	fresh, err := sql.Open("sqlite", "file:"+name+"?_pragma=user_version(3)")
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if err := fresh.Ping(); err != nil {
		t.Fatal(err)
	}
	if v := userVersionOf(t, name); v != 0 {
		t.Fatalf("the database file has user_version %d before the capturer ran a checkpoint: copied without staging", v)
	}
	step(t, c)
	out, _ := rebuild(t, c.Dir())
	staged, err := sql.Open("sqlite", out)
	if err != nil {
		t.Fatal(err)
	}
	defer staged.Close()
	var v int
	if err := staged.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != 3 {
		t.Fatalf("user_version of the staged copy is %d (%v), the database has 3", v, err)
	}
}

// Connections that open with a PRAGMA that writes, beside writers and the
// checkpoints of the capturer, leave a staged copy that is the database.
func TestStageDSNPragmaBesideWriters(t *testing.T) {
	name := filepath.Join(t.TempDir(), "x.db")
	opt := testOptions(t)
	opt.Interval = time.Millisecond
	opt.CheckpointFrames = 16
	c := open(t, name, opt)
	db := openApp(t, name)
	run(t, db, "CREATE TABLE t(x)")
	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for !stop.Load() {
				if _, err := db.Exec("INSERT INTO t VALUES (randomblob(500))"); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	for range 40 {
		fresh, err := sql.Open("sqlite", "file:"+name+"?_pragma=user_version(3)&_pragma=application_id(9)")
		if err != nil {
			t.Fatal(err)
		}
		if err := fresh.Ping(); err != nil {
			t.Error(err)
		}
		fresh.Close()
	}
	stop.Store(true)
	wg.Wait()
	step(t, c)
	var want int
	if err := db.QueryRow("SELECT count(*) FROM t").Scan(&want); err != nil {
		t.Fatal(err)
	}
	out, _ := rebuild(t, c.Dir())
	staged, err := sql.Open("sqlite", out)
	if err != nil {
		t.Fatal(err)
	}
	defer staged.Close()
	var got, v, id int
	if err := staged.QueryRow("SELECT count(*) FROM t").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if err := staged.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	if err := staged.QueryRow("PRAGMA application_id").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if got != want || v != 3 || id != 9 {
		t.Fatalf("staged copy has %d rows, user_version %d, application_id %d, want %d, 3, 9", got, v, id, want)
	}
}
