// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build (linux || darwin) && (amd64 || arm64)

package vfs

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func isRoot() bool { return os.Geteuid() == 0 }

// umask returns the process umask without changing it.
func umask() os.FileMode {
	m := syscall.Umask(0)
	syscall.Umask(m)
	return os.FileMode(m)
}

func modeOf(t *testing.T, name string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestOpenCreate(t *testing.T) {
	name := filepath.Join(t.TempDir(), "test.db")
	f, out, rc := Open(name, mainDB)
	if rc != OK {
		t.Fatalf("Open = %d", rc)
	}
	defer f.Close()
	if out != mainDB {
		t.Errorf("outFlags = %#x, want %#x", out, mainDB)
	}
	if got, want := modeOf(t, name), 0644&^umask(); got != want {
		t.Errorf("mode = %v, want %v", got, want)
	}
	if rc := f.WriteAt([]byte("hello"), 0); rc != OK {
		t.Fatalf("WriteAt = %d", rc)
	}
	if size, rc := f.Size(); rc != OK || size != 5 {
		t.Errorf("Size = %d, %d", size, rc)
	}
}

func TestOpenReadOnlyFallback(t *testing.T) {
	if isRoot() {
		t.Skip("root can write a read-only file")
	}
	name := filepath.Join(t.TempDir(), "ro.db")
	if err := os.WriteFile(name, []byte("data"), 0444); err != nil {
		t.Fatal(err)
	}
	f, out, rc := Open(name, mainDB)
	if rc != OK {
		t.Fatalf("Open = %d", rc)
	}
	defer f.Close()
	if out&OpenReadOnly == 0 || out&(OpenReadWrite|OpenCreate) != 0 {
		t.Errorf("outFlags = %#x, want read-only", out)
	}
	if out&OpenMainDB == 0 {
		t.Errorf("outFlags = %#x lost the file type", out)
	}
	buf := make([]byte, 4)
	if rc := f.ReadAt(buf, 0); rc != OK || string(buf) != "data" {
		t.Errorf("ReadAt = %d, %q", rc, buf)
	}
	if rc := f.WriteAt([]byte("x"), 0); rc != IOErrWrite {
		t.Errorf("WriteAt on read-only = %d, want IOErrWrite", rc)
	}
	// A write lock cannot be taken on a read-only descriptor.
	if rc := f.Lock(LockShared); rc != OK {
		t.Fatalf("Lock(SHARED) = %d", rc)
	}
	if rc := f.Lock(LockReserved); rc == OK {
		t.Errorf("Lock(RESERVED) on read-only = OK")
	}
}

func TestOpenReadOnlyDirectory(t *testing.T) {
	if isRoot() {
		t.Skip("root can write a read-only directory")
	}
	dir := t.TempDir()
	db := filepath.Join(dir, "test.db")
	if err := os.WriteFile(db, nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0755)

	// A new journal cannot be made in a directory that cannot be written.
	if _, _, rc := Open(db+"-journal", mainJrnl); rc != ReadOnlyDirectory {
		t.Errorf("Open journal = %d, want ReadOnlyDirectory", rc)
	}
	// The database itself still opens read-write.
	f := openT(t, db, mainDB)
	if rc := f.WriteAt([]byte("x"), 0); rc != OK {
		t.Errorf("WriteAt = %d", rc)
	}
}

func TestOpenNoFollow(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.db")
	link := filepath.Join(dir, "link.db")
	if err := os.WriteFile(target, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	// As os_unix, the last part of the name is never a symbolic link.
	// FullPathname resolves links before SQLite opens a file.
	if _, _, rc := Open(link, mainDB); rc != CantOpen {
		t.Errorf("Open of a symbolic link = %d, want CantOpen", rc)
	}
}

func TestJournalTakesDatabaseMode(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "test.db")
	openT(t, db, mainDB)
	if err := os.Chmod(db, 0600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		suffix string
		flags  int
	}{
		{"-journal", mainJrnl},
		{"-wal", walFile},
	} {
		openT(t, db+c.suffix, c.flags)
		if got := modeOf(t, db+c.suffix); got != 0600 {
			t.Errorf("mode of %s = %v, want 0600", c.suffix, got)
		}
	}
	// The database must exist to give its mode.
	if _, _, rc := Open(filepath.Join(dir, "none.db-wal"), walFile); rc != IOErrFstat {
		t.Errorf("Open WAL without database = %d, want IOErrFstat", rc)
	}
}

func TestTempFile(t *testing.T) {
	f := openT(t, "", tempJrnl)
	data := []byte("temporary")
	if rc := f.WriteAt(data, 100); rc != OK {
		t.Fatalf("WriteAt = %d", rc)
	}
	buf := make([]byte, len(data))
	if rc := f.ReadAt(buf, 100); rc != OK || !bytes.Equal(buf, data) {
		t.Fatalf("ReadAt = %d, %q", rc, buf)
	}
	// The file has no name left: it goes away when it is closed.
	var st syscall.Stat_t
	if err := syscall.Fstat(f.fd, &st); err != nil {
		t.Fatal(err)
	}
	if st.Nlink != 0 {
		t.Errorf("temp file has %d links, want 0", st.Nlink)
	}
	if rc := f.Close(); rc != OK {
		t.Errorf("Close = %d", rc)
	}
}

func TestTempFileDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SQLITE_TMPDIR", dir)
	f := openT(t, "", tempJrnl)
	if rc := f.WriteAt([]byte("x"), 0); rc != OK {
		t.Fatalf("WriteAt = %d", rc)
	}
	// Nothing is left behind in the directory, open or closed.
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		t.Errorf("temp dir holds %v", ents)
	}
}

func TestSync(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "sync.db")
	f := openT(t, db, mainDB)
	if f.dirSync {
		t.Error("main database marked for directory sync")
	}
	for _, flags := range []int{SyncNormal, SyncFull, SyncNormal | SyncDataOnly, SyncFull | SyncDataOnly} {
		if rc := f.Sync(flags); rc != OK {
			t.Errorf("Sync(%#x) = %d", flags, rc)
		}
	}
	j := openT(t, db+"-journal", mainJrnl)
	if !j.dirSync {
		t.Error("new journal not marked for directory sync")
	}
	if rc := j.Sync(SyncNormal); rc != OK {
		t.Errorf("Sync = %d", rc)
	}
	if j.dirSync {
		t.Error("directory sync not done on the first Sync")
	}
}

func TestHasMoved(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "moved.db")
	f := openT(t, name, mainDB)
	if f.HasMoved() {
		t.Error("HasMoved before rename")
	}
	if err := os.Rename(name, name+"2"); err != nil {
		t.Fatal(err)
	}
	if !f.HasMoved() {
		t.Error("HasMoved after rename = false")
	}
	// Another file at the old name is not this file.
	if err := os.WriteFile(name, nil, 0644); err != nil {
		t.Fatal(err)
	}
	if !f.HasMoved() {
		t.Error("HasMoved with a new file at the name = false")
	}
}

func TestDeviceCharacteristics(t *testing.T) {
	f := openT(t, filepath.Join(t.TempDir(), "dc.db"), mainDB)
	if got := f.SectorSize(); got != 4096 {
		t.Errorf("SectorSize = %d", got)
	}
	if got := f.DeviceCharacteristics(); got != IOCapSubpageRead {
		t.Errorf("DeviceCharacteristics = %#x", got)
	}
}

func TestAccess(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	full := filepath.Join(dir, "full")
	ro := filepath.Join(dir, "ro")
	os.WriteFile(empty, nil, 0644)
	os.WriteFile(full, []byte("x"), 0644)
	os.WriteFile(ro, []byte("x"), 0444)

	for _, c := range []struct {
		name  string
		flags int
		want  bool
	}{
		{filepath.Join(dir, "missing"), AccessExists, false},
		{empty, AccessExists, false}, // an empty file counts as missing, as os_unix
		{full, AccessExists, true},
		{dir, AccessExists, true},
		{full, AccessReadWrite, true},
		{ro, AccessReadWrite, isRoot()},
		{ro, AccessRead, true},
		{filepath.Join(dir, "missing"), AccessReadWrite, false},
	} {
		got, rc := Access(c.name, c.flags)
		if rc != OK || got != c.want {
			t.Errorf("Access(%s, %d) = %v, %d, want %v", filepath.Base(c.name), c.flags, got, rc, c.want)
		}
	}
}

func TestFullPathname(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	if err := os.MkdirAll("a/b", 0755); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct{ in, want string }{
		{"test.db", dir + "/test.db"},
		{"./a/./b/../test.db", dir + "/a/test.db"},
		{"a//b///test.db", dir + "/a/b/test.db"},
		{"/x/y/../z.db", "/x/z.db"},
		{"/../../z.db", "/z.db"},
	} {
		got, rc := FullPathname(c.in)
		if rc != OK || got != c.want {
			t.Errorf("FullPathname(%q) = %q, %d, want %q", c.in, got, rc, c.want)
		}
	}

	// Symbolic links are followed, and the result says so.
	if err := os.Symlink("a/b", "link"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir+"/a", "abs"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ in, want string }{
		{"link/test.db", dir + "/a/b/test.db"},
		{"abs/b/test.db", dir + "/a/b/test.db"},
		{"link/../test.db", dir + "/a/test.db"},
	} {
		got, rc := FullPathname(c.in)
		if rc != OKSymlink || got != c.want {
			t.Errorf("FullPathname(%q) = %q, %d, want %q, OKSymlink", c.in, got, rc, c.want)
		}
	}

	// A loop of links fails.
	os.Symlink("loop2", "loop1")
	os.Symlink("loop1", "loop2")
	if _, rc := FullPathname("loop1"); rc != CantOpen {
		t.Errorf("FullPathname of a link loop = %d, want CantOpen", rc)
	}

	// The root alone and a name too long for MaxPathname fail.
	if _, rc := FullPathname("/"); rc != CantOpen {
		t.Errorf("FullPathname(/) = %d, want CantOpen", rc)
	}
	if _, rc := FullPathname("/" + strings.Repeat("x", MaxPathname)); rc != CantOpen {
		t.Errorf("FullPathname of a long name = %d, want CantOpen", rc)
	}
}

func TestOpenModeOf(t *testing.T) {
	// As os_unix, a main database opened through a URI with modeof= is
	// made with the mode of that file. Journals keep taking the mode of
	// their database.
	dir := t.TempDir()
	ref := filepath.Join(dir, "ref")
	if err := os.WriteFile(ref, nil, 0600); err != nil {
		t.Fatal(err)
	}
	os.Chmod(ref, 0600)
	db := filepath.Join(dir, "new.db")
	f, _, rc := OpenWith(db, mainDB|OpenURI, OpenOptions{ModeOf: ref})
	if rc != OK {
		t.Fatalf("Open = %d", rc)
	}
	f.Close()
	if got := modeOf(t, db); got != 0600 {
		t.Errorf("mode = %v, want 0600", got)
	}
	// Without SQLITE_OPEN_URI the parameter is not looked at.
	plain := filepath.Join(dir, "plain.db")
	openT2 := func(name string, flags int, o OpenOptions) int {
		f, _, rc := OpenWith(name, flags, o)
		if rc == OK {
			f.Close()
		}
		return rc
	}
	if rc := openT2(plain, mainDB, OpenOptions{ModeOf: ref}); rc != OK {
		t.Fatalf("Open = %d", rc)
	}
	if got, want := modeOf(t, plain), 0644&^umask(); got != want {
		t.Errorf("mode without URI = %v, want %v", got, want)
	}
	// A modeof file that is not there fails the open, and makes nothing.
	missing := filepath.Join(dir, "missing.db")
	if rc := openT2(missing, mainDB|OpenURI, OpenOptions{ModeOf: filepath.Join(dir, "none")}); rc != IOErrFstat {
		t.Errorf("Open with a missing modeof = %d, want IOErrFstat", rc)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("database made anyway: %v", err)
	}
	// The journal of the new database takes its mode, not modeof's.
	os.Chmod(ref, 0640)
	if rc := openT2(db+"-journal", mainJrnl|OpenURI, OpenOptions{ModeOf: ref}); rc != OK {
		t.Fatalf("Open journal = %d", rc)
	}
	if got := modeOf(t, db+"-journal"); got != 0600 {
		t.Errorf("journal mode = %v, want 0600", got)
	}
}

// A write that fails leaves in the file no byte it was not given. On APFS
// a pwrite that would make a file longer and fails partway (here half of
// its buffer cannot be read, as when the process is killed while the
// kernel pages the buffer in) leaves the file longer all the same, and the
// new bytes are often those of a removed file. In a new rollback journal
// they were once the header of an earlier journal of the same database,
// which the next open played back, cutting the database short. Whether old
// bytes show up depends on the free blocks of the disk, so without the fix
// this test fails often but not on every run.
func TestFailedWriteAddsNoOldBytes(t *testing.T) {
	pg := unix.Getpagesize()
	m, err := unix.Mmap(-1, 0, 2*pg, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Munmap(m)
	if err := unix.Mprotect(m[pg:], unix.PROT_NONE); err != nil {
		t.Fatal(err)
	}
	// 256 bytes that can be read, then 256 that cannot.
	const given = 0xa5
	for i := pg - 256; i < pg; i++ {
		m[i] = given
	}
	buf := unsafe.Slice(&m[pg-256], 512)

	dir := t.TempDir()
	db := filepath.Join(dir, "test.db")
	openT(t, db, mainDB)
	removed := bytes.Repeat([]byte("removed "), 4096)
	for i := range 200 {
		// Blocks that held data, free again.
		old := filepath.Join(dir, "old")
		if err := os.WriteFile(old, removed, 0o644); err != nil {
			t.Fatal(err)
		}
		of, err := os.Open(old)
		if err != nil {
			t.Fatal(err)
		}
		of.Sync()
		of.Close()
		if err := os.Remove(old); err != nil {
			t.Fatal(err)
		}

		j, _, rc := Open(db+"-journal", mainJrnl)
		if rc != OK {
			t.Fatalf("Open = %d", rc)
		}
		if rc := j.WriteAt(buf, 0); rc != IOErrWrite {
			t.Fatalf("WriteAt from memory that cannot be read = %d, want IOErrWrite", rc)
		}
		b, err := os.ReadFile(db + "-journal")
		if err != nil {
			t.Fatal(err)
		}
		for k, c := range b {
			if c != 0 && c != given {
				t.Fatalf("failed write %d: the journal of %d bytes holds at %d a byte no write gave it", i+1, len(b), k)
			}
		}
		j.Close()
		if err := os.Remove(db + "-journal"); err != nil {
			t.Fatal(err)
		}
	}
}
