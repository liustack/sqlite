// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replica

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/superfly/ltx"

	"github.com/liustack/sqlite"
	"github.com/liustack/sqlite/internal/csqlite"
)

// replicated makes the database name with queries, replicates it and
// closes it, and returns what it holds.
func replicated(t *testing.T, name string, cfg config, queries ...string) string {
	t.Helper()
	setUp(t, name, queries...)
	r := newReplica(t, name, cfg)
	syncNow(t, r)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	return dump(t, name)
}

// replace puts the database file from in place of the database name, as a
// copy by hand would: the WAL and shared memory go, the staging stays.
func replace(t *testing.T, name, from string) {
	t.Helper()
	b, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"-wal", "-shm"} {
		os.Remove(name + s)
	}
	if err := os.WriteFile(name, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// sumOf is the LTX checksum of the database file name, as the replicator
// works it out.
func sumOf(t *testing.T, name string) ltx.Checksum {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	const size = 4096
	var sum ltx.Checksum
	for p := 0; p*size < len(b); p++ {
		sum ^= ltx.ChecksumPage(uint32(p+1), b[p*size:(p+1)*size])
	}
	return sum | ltx.ChecksumFlag
}

// movedAside checks that RemoveLocal moved the database name aside, and
// that the copy there holds want.
func movedAside(t *testing.T, name, movedTo string, err error, want string) {
	t.Helper()
	if err != nil || movedTo == "" {
		t.Fatalf("RemoveLocal: %q %v, want the files moved aside", movedTo, err)
	}
	if got := dump(t, filepath.Join(movedTo, filepath.Base(name))); got != want {
		t.Fatalf("moved aside\n%s\nwant\n%s", got, want)
	}
	if left := localFiles(name); len(left) != 0 {
		t.Fatalf("left: %v", left)
	}
}

// Two databases whose pages are the same but for two of them swapped have
// the same LTX checksum. RemoveLocal compares the pages: the local one is
// not the replica's, and is moved aside.
func TestRemoveLocalSwappedPages(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	replicated(t, name, cfg, "CREATE TABLE b(x INTEGER)", "INSERT INTO t VALUES (11)", "INSERT INTO b VALUES (22)")
	other := filepath.Join(t.TempDir(), "other.db")
	setUp(t, other, "CREATE TABLE b(x INTEGER)", "INSERT INTO t VALUES (22)", "INSERT INTO b VALUES (11)")
	if sumOf(t, name) != sumOf(t, other) {
		t.Skip("the two databases do not have the same checksum here")
	}
	want := dump(t, other)
	replace(t, name, other)
	movedTo, err := RemoveLocal(context.Background(), name, cfg.store())
	movedAside(t, name, movedTo, err, want)
}

// A replica that cannot be restored, though its last file ends where the
// database is, does not hold the database: RemoveLocal moves it aside.
func TestRemoveLocalReplicaDamaged(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	replicated(t, name, cfg, "INSERT INTO t VALUES (1)")
	db := openApp(t, name)
	startOn(t, db, cfg)
	run(t, db, "INSERT INTO t VALUES (2)")
	if _, err := Sync(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	want := dump(t, name)
	client, path, err := cfg.store().client()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	files, err := listRemote(ctx, client, path)
	if err != nil || len(files) < 2 {
		t.Fatalf("%d files %v", len(files), err)
	}
	// The first file, which every restore starts from.
	if err := client.Delete(ctx, files[0].key); err != nil {
		t.Fatal(err)
	}
	movedTo, err := RemoveLocal(ctx, name, cfg.store())
	movedAside(t, name, movedTo, err, want)
}

// A database put back from an older copy, beside the staging that ends
// where the replica ends, is moved aside: RemoveLocal stages and uploads
// nothing of it.
func TestRemoveLocalOlderCopy(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	replicated(t, name, cfg, "INSERT INTO t VALUES (1)")
	old := filepath.Join(t.TempDir(), "old.db")
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, b, 0o644); err != nil {
		t.Fatal(err)
	}
	want := dump(t, old)
	db := openApp(t, name)
	startOn(t, db, cfg)
	run(t, db, "INSERT INTO t VALUES (2)")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	client, path, err := cfg.store().client()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	before, err := listRemote(ctx, client, path)
	if err != nil {
		t.Fatal(err)
	}
	replace(t, name, old)
	movedTo, err := RemoveLocal(ctx, name, cfg.store())
	movedAside(t, name, movedTo, err, want)
	after, err := listRemote(ctx, client, path)
	if err != nil || len(after) != len(before) {
		t.Fatalf("%d files in the replica, %d before (%v)", len(after), len(before), err)
	}
}

// RemoveLocal of a database the replica does not hold, with an empty
// replica and no staging, moves it aside and leaves nothing at the path,
// not a staging folder of its own.
func TestRemoveLocalEmptyReplica(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	setUp(t, name, "INSERT INTO t VALUES (3)")
	want := dump(t, name)
	movedTo, err := RemoveLocal(context.Background(), name, cfg.store())
	movedAside(t, name, movedTo, err, want)
}

// A move aside that stopped half way goes on into the same folder the next
// time, and Start fails until it did.
func TestRemoveLocalMoveGoesOn(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	setUp(t, name, "INSERT INTO t VALUES (4)")
	if err := os.MkdirAll(name+"-replica", 0o755); err != nil {
		t.Fatal(err)
	}
	want := dump(t, name)
	stop := errors.New("stopped")
	movingHook = func(f string) error {
		if f == name+"-replica" {
			return stop
		}
		return nil
	}
	movedTo, err := RemoveLocal(context.Background(), name, cfg.store())
	movingHook = nil
	if !errors.Is(err, stop) || movedTo == "" {
		t.Fatalf("RemoveLocal stopped: %q %v", movedTo, err)
	}
	// No database is made at the path meanwhile, which RemoveLocal would
	// never move over the one it moved aside.
	if db, err := sqlite.Open(name); err == nil || !strings.Contains(err.Error(), "RemoveLocal") {
		if err == nil {
			db.Close()
		}
		t.Fatalf("sqlite.Open while a move aside did not end: %v", err)
	}
	again, err := RemoveLocal(context.Background(), name, cfg.store())
	if again != movedTo {
		t.Fatalf("RemoveLocal again moved into %q, the first into %q (%v)", again, movedTo, err)
	}
	movedAside(t, name, again, err, want)
	if _, err := os.Stat(filepath.Join(movedTo, filepath.Base(name)+"-replica")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(intentName(name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the note of the move is left: %v", err)
	}
}

// RemoveLocal through a symbolic link removes the files of the database it
// names, as SQLite opens them.
func TestRemoveLocalSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on windows")
	}
	cfg := testConfig(t)
	dir := t.TempDir()
	name := filepath.Join(dir, "real.db")
	replicated(t, name, cfg, "INSERT INTO t VALUES (5)")
	alias := filepath.Join(dir, "alias.db")
	if err := os.Symlink("real.db", alias); err != nil {
		t.Fatal(err)
	}
	movedTo, err := RemoveLocal(context.Background(), alias, cfg.store())
	if err != nil || movedTo != "" {
		t.Fatalf("RemoveLocal: %q %v", movedTo, err)
	}
	if left := localFiles(name); len(left) != 0 {
		t.Fatalf("left: %v", left)
	}
}

// No process opens the database between the check and the removal: a
// write tried then fails, and is not lost.
func TestRemoveLocalHoldsTheDatabase(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	replicated(t, name, cfg, "INSERT INTO t VALUES (6)")
	var wrote error
	removeChecked = func() {
		raw, err := openOutside(name)
		if err != nil {
			wrote = err
			return
		}
		defer raw.Close()
		wrote = raw.Exec("INSERT INTO t VALUES (7)")
	}
	movedTo, err := RemoveLocal(context.Background(), name, cfg.store())
	removeChecked = nil
	if err != nil || movedTo != "" {
		t.Fatalf("RemoveLocal: %q %v", movedTo, err)
	}
	if wrote == nil {
		t.Fatal("a write between the check and the removal went through")
	}
	// The note keeps it out, not only the lock of the connection, which
	// windows closes before it removes the files.
	if !strings.Contains(wrote.Error(), "RemoveLocal") {
		t.Fatalf("the write between the check and the removal failed for %v, not for the note of RemoveLocal", wrote)
	}
}

// openOutside opens the database name from outside the driver, as another
// program would, and waits for no lock.
func openOutside(name string) (*csqlite.Conn, error) {
	return csqlite.Open(name, csqlite.OpenReadWrite|csqlite.OpenNoMutex, "")
}

// A RemoveLocal stopped once it wrote the note of its move, before it made
// the folder, goes on the next time: the folder is made, and the files
// moved into it. A rename that fails because the folder is not there is
// not a file already moved.
func TestRemoveLocalFolderNotMade(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	setUp(t, name, "INSERT INTO t VALUES (8)")
	want := dump(t, name)
	dir := name + ".removed-stopped"
	if err := os.WriteFile(intentName(name), []byte(filepath.Base(dir)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	movedTo, err := RemoveLocal(context.Background(), name, cfg.store())
	if movedTo != dir {
		t.Fatalf("RemoveLocal moved into %q, the note says %q (%v)", movedTo, dir, err)
	}
	movedAside(t, name, movedTo, err, want)
}

// A RemoveLocal killed half way through its move leaves the database where
// no program opens it: sqlite.Open fails, and makes no empty database whose
// first connection would delete a WAL left at the path. The next RemoveLocal
// moves the rest, and the database moved aside holds every commit, also
// those that were only in the WAL.
func TestRemoveLocalKilledThenOpened(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	setUp(t, name, "INSERT INTO t VALUES (1)")
	// A writer killed once it committed: the row is in the WAL only.
	raw, err := openOutside(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Exec("INSERT INTO t VALUES (2)"); err != nil {
		t.Fatal(err)
	}
	if err := raw.NoCheckpointOnClose(); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	a := startProc(t, cfg)
	if out := a.must("remove-hang " + name); out != "moving" {
		t.Fatalf("remove-hang: %q", out)
	}
	a.kill()
	// The program starts as the docs say.
	down := Store{URL: "s3://bucket/app.db?endpoint=http://127.0.0.1:1&region=us-east-1"}
	db, err := sqlite.Open(name)
	if err == nil {
		err = Start(context.Background(), db, down)
		db.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "RemoveLocal") {
		t.Fatalf("the program opened a database whose RemoveLocal did not end: %v", err)
	}
	movedTo, err := RemoveLocal(context.Background(), name, down)
	if err != nil || movedTo == "" {
		t.Fatalf("RemoveLocal again: %q %v", movedTo, err)
	}
	if left := localFiles(name); len(left) != 0 {
		t.Fatalf("left: %v", left)
	}
	moved := openDB(t, filepath.Join(movedTo, "app.db"))
	var n int
	if err := moved.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil || n != 2 {
		t.Fatalf("the database moved aside holds %d rows (%v), want 2", n, err)
	}
}
