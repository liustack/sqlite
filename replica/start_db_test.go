// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replica

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superfly/ltx"

	"github.com/liustack/sqlite"
	"github.com/liustack/sqlite/internal/csqlite"
	"github.com/liustack/sqlite/replica/internal/capture"
)

// openApp opens name as the docs do, with sqlite.Open, until the test ends.
func openApp(t *testing.T, name string) *sql.DB {
	t.Helper()
	db, err := sqlite.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// startOn starts replicating db with cfg.
func startOn(t *testing.T, db *sql.DB, cfg config, opts ...Option) *replicator {
	t.Helper()
	r, err := start(context.Background(), db, cfg.store(), false, append(cfg.options(), opts...))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// replicatorOf is the replicator Start started on db.
func replicatorOf(t *testing.T, db *sql.DB) *replicator {
	t.Helper()
	running.Lock()
	defer running.Unlock()
	r := running.dbs[db]
	if r == nil {
		t.Fatal("not replicated")
	}
	return r
}

// setUp makes the database name with a table t, from outside the driver,
// as a program run before would have: a write of this process through the
// driver would make Start fail.
func setUp(t *testing.T, name string, queries ...string) {
	t.Helper()
	outside(t, name, append([]string{"CREATE TABLE t(x INTEGER)"}, queries...)...)
}

// outside runs queries on the database name in WAL mode from outside the
// driver, as a program run before or another process would.
func outside(t testing.TB, name string, queries ...string) {
	t.Helper()
	raw, err := csqlite.Open(name, csqlite.OpenReadWrite|csqlite.OpenCreate|csqlite.OpenNoMutex, "")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, q := range append([]string{"PRAGMA journal_mode=WAL"}, queries...) {
		if err := raw.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// logs is a logger that keeps what it is given.
type logs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *logs) logger() *slog.Logger { return slog.New(slog.NewTextHandler(l, nil)) }

// Start after sqlite.Open replicates what the program writes after it.
func TestStartAfterOpen(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	db := openApp(t, name)
	if err := Start(context.Background(), db, cfg.store(), cfg.options()...); err != nil {
		t.Fatal(err)
	}
	run(t, db, "CREATE TABLE t(x)", "INSERT INTO t VALUES (1)")
	p, err := Sync(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	if txid := sameAs(t, cfg, name); p.TXID != uint64(txid) || p.Time.IsZero() {
		t.Fatalf("Sync gave %+v, the replica ends at %s", p, txid)
	}
}

// A database opened with sql.Open is replicated as one of sqlite.Open, and
// its Close ends replication: the next Start goes on without a full copy,
// and a new machine restores it.
func TestStartSQLOpen(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	db, err := sql.Open("sqlite", name)
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlite.OptimizePool(db); err != nil {
		t.Fatal(err)
	}
	startOn(t, db, cfg)
	run(t, db, "CREATE TABLE t(x)", "INSERT INTO t VALUES (1)")
	if _, err := Sync(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	sameAs(t, cfg, name)
	run(t, db, "INSERT INTO t VALUES (2)")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// The last commit is in the replica, and the file is no longer.
	sameAs(t, cfg, name)
	if f := reported(t, name); f != nil && f.Replica != nil {
		t.Fatalf("replicated after db.Close: %+v", f.Replica)
	}

	db, err = sql.Open("sqlite", name)
	if err != nil {
		t.Fatal(err)
	}
	r := startOn(t, db, cfg)
	run(t, db, "INSERT INTO t VALUES (3)")
	if _, err := Sync(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	if n := r.c.FullCopies(); n != 0 {
		t.Fatalf("%d full copies", n)
	}
	want := dump(t, name)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	other := filepath.Join(t.TempDir(), "app.db")
	db, err = sql.Open("sqlite", other)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	startOn(t, db, cfg)
	if got := dump(t, other); got != want {
		t.Fatalf("the new machine has\n%s\nwant\n%s", got, want)
	}
}

// heldConns takes n connections of db at once.
func heldConns(t *testing.T, db *sql.DB, n int) []*sql.Conn {
	t.Helper()
	var cs []*sql.Conn
	for range n {
		c, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		cs = append(cs, c)
	}
	return cs
}

// Connections open before Start are set up for replication: no automatic
// checkpoints, the PRAGMAs that would checkpoint refused, and the WAL
// followed with no full copy.
func TestStartExistingConnections(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	setUp(t, name)
	db := openApp(t, name)
	cs := heldConns(t, db, 8)
	for _, c := range cs {
		if _, err := c.ExecContext(ctx, "PRAGMA wal_autocheckpoint=1"); err != nil {
			t.Fatal(err)
		}
	}
	r := startOn(t, db, cfg)
	for i, c := range cs {
		var n int
		if err := c.QueryRowContext(ctx, "PRAGMA wal_autocheckpoint").Scan(&n); err != nil || n != 0 {
			t.Errorf("connection %d: wal_autocheckpoint %d %v", i, n, err)
		}
		if _, err := c.ExecContext(ctx, "PRAGMA wal_checkpoint"); !errors.Is(err, csqlite.ErrGuarded) {
			t.Errorf("connection %d: PRAGMA wal_checkpoint: %v", i, err)
		}
		for j := range 20 {
			if _, err := c.ExecContext(ctx, "INSERT INTO t VALUES (?)", i*100+j); err != nil {
				t.Fatal(err)
			}
		}
	}
	syncNow(t, &testReplica{r, db})
	sameAs(t, cfg, name)
	if n := r.c.FullCopies(); n != 0 {
		t.Fatalf("%d full copies", n)
	}
}

// waitLockWaits waits until the writes of the process to the file name
// waited n times for its write lock.
func waitLockWaits(t *testing.T, name string, n int64) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if f := reported(t, name); f != nil && f.Writes.LockWaits >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("fewer than %d waits for the write lock", n)
		}
	}
}

// Writes in flight as Start attaches the database, which wait for the write
// lock behind it, commit after it: the replica has every one that returned,
// with no full copy.
func TestStartNoCommitMissed(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	setUp(t, name)
	db := openApp(t, name)
	// The write lock is held, without a write, by a connection of another
	// key: it runs no batch of the writers' statements as it gives the lock
	// back, which goes to Start, first in line.
	other, err := sql.Open("sqlite", name+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	holder, err := other.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	waits := reported(t, name).Writes.LockWaits
	started := make(chan error, 1)
	go func() { _, err := start(ctx, db, cfg.store(), false, cfg.options()); started <- err }()
	waitLockWaits(t, name, waits+1)

	const writers = 64
	var acked [writers]atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for g := range writers {
		wg.Go(func() {
			for i := int64(1); ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := db.Exec("INSERT INTO t VALUES (?)", int64(g)<<32|i); err != nil {
					t.Error(err)
					return
				}
				acked[g].Store(i)
			}
		})
	}
	waitLockWaits(t, name, waits+1+writers)
	if _, err := holder.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	holder.Close()
	if err := <-started; err != nil {
		t.Fatalf("Start: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	close(stop)
	wg.Wait()
	r := replicatorOf(t, db)
	syncNow(t, &testReplica{r, db})
	out, _ := rebuild(t, cfg)
	check, err := sql.Open("sqlite", out)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	for g := range writers {
		var n int64
		if err := check.QueryRow("SELECT count(*) FROM t WHERE x >> 32 = ?", g).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != acked[g].Load() {
			t.Errorf("writer %d: %d rows in the replica, %d writes returned", g, n, acked[g].Load())
		}
	}
	if n := r.c.FullCopies(); n != 0 {
		t.Fatalf("%d full copies", n)
	}
}

// A statement prepared before Start that would checkpoint is refused once
// it runs after.
func TestStartStmtPrepared(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	db := openApp(t, name)
	stmt, err := db.Prepare("PRAGMA wal_checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	startOn(t, db, cfg)
	if _, err := stmt.Exec(); !errors.Is(err, csqlite.ErrGuarded) {
		t.Fatalf("PRAGMA wal_checkpoint prepared before Start: %v", err)
	}
}

// A connection with another database attached runs no checkpoint of the
// replicated file once Start ran, though SQLite runs its automatic
// checkpoints.
func TestStartAttachedConn(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	dir := t.TempDir()
	name := filepath.Join(dir, "app.db")
	setUp(t, name)
	db := openApp(t, name)
	c := heldConns(t, db, 1)[0]
	if _, err := c.ExecContext(ctx, "ATTACH ? AS other", filepath.Join(dir, "other.db")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(ctx, "PRAGMA wal_autocheckpoint=1"); err != nil {
		t.Fatal(err)
	}
	r := startOn(t, db, cfg)
	for i := range 50 {
		if _, err := c.ExecContext(ctx, "INSERT INTO t VALUES (?)", i); err != nil {
			t.Fatal(err)
		}
	}
	syncNow(t, &testReplica{r, db})
	sameAs(t, cfg, name)
	if n := r.c.FullCopies(); n != 0 {
		t.Fatalf("%d full copies: a checkpoint ran", n)
	}
}

// A connection outside the driver that checkpoints after Start, as a
// statement that started before Start could once, cuts frames that were
// not staged: a full copy follows, and the replica is whole.
func TestStartLateCheckpointFullCopy(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	setUp(t, name)
	db := openApp(t, name)
	r := startOn(t, db, cfg)
	run(t, db, "INSERT INTO t VALUES (1)")
	writeOutside(t, r.name)
	run(t, db, "INSERT INTO t VALUES (2)")
	syncNow(t, &testReplica{r, db})
	sameAs(t, cfg, name)
	if n := r.c.FullCopies(); n != 1 {
		t.Fatalf("%d full copies, want 1", n)
	}
}

// A program that writes before Start fails at once, with what to do, and
// nothing is replicated.
func TestStartAfterWriteFails(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	db := openApp(t, name)
	run(t, db, "CREATE TABLE t(x)")
	err := Start(context.Background(), db, cfg.store(), cfg.options()...)
	if err == nil || !strings.Contains(err.Error(), "right after sqlite.Open") {
		t.Fatalf("Start after a write: %v", err)
	}
	if f := reported(t, name); f == nil || f.Replica != nil {
		t.Fatalf("replicated: %+v", f)
	}
	if _, err := db.Exec("PRAGMA wal_checkpoint"); err != nil {
		t.Fatalf("PRAGMA wal_checkpoint after a Start that failed: %v", err)
	}
	if _, err := Status(db); err == nil {
		t.Fatal("Status of a database Start failed on")
	}
}

// A PRAGMA of the DSN that writes is not a write of the program.
func TestStartAfterDSNPragma(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	db, err := sqlite.Open(name + "?_pragma=user_version(3)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	startOn(t, db, cfg)
}

// writeOutside writes to the database name, and checkpoints it, through a
// connection outside the driver, as another process would.
func writeOutside(t *testing.T, name string, queries ...string) {
	t.Helper()
	raw, err := csqlite.Open(name, csqlite.OpenReadWrite|csqlite.OpenNoMutex, "")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// A connection checkpoints a WAL once it has read the database.
	for _, q := range append([]string{"SELECT 1 FROM sqlite_schema"}, queries...) {
		if err := raw.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if n, _, err := raw.Checkpoint(csqlite.CheckpointTruncate); err != nil || n != 0 {
		t.Fatalf("checkpoint: %d frames left, %v", n, err)
	}
}

// Another process that wrote to the database and checkpointed before Start
// costs a full copy, and nothing is lost.
func TestStartOtherProcessWrote(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	r := newReplica(t, name, cfg)
	run(t, openDB(t, name), "CREATE TABLE t(x)", "INSERT INTO t VALUES (1)")
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	writeOutside(t, name, "INSERT INTO t VALUES (2)")
	db := openApp(t, name)
	r2 := startOn(t, db, cfg)
	syncNow(t, &testReplica{r2, db})
	sameAs(t, cfg, name)
	if n := r2.c.FullCopies(); n != 1 {
		t.Fatalf("%d full copies, want 1", n)
	}
}

// history0 writes a few rows to a replicated database on one machine and
// closes it, and returns what it holds and the TXID the replica ends at.
func history0(t *testing.T, cfg config) (string, ltx.TXID) {
	t.Helper()
	name := filepath.Join(t.TempDir(), "app.db")
	r := newReplica(t, name, cfg)
	db := openDB(t, name)
	run(t, db, "CREATE TABLE t(x)", "INSERT INTO t VALUES ('a'), ('b')", "CREATE INDEX tx ON t(x)", "INSERT INTO t VALUES ('c')")
	syncNow(t, r)
	db.Close()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	return dump(t, name), r.uploaded()
}

// On a new machine, Start restores the replica into the database
// sqlite.Open made, with no upload, and says so.
func TestStartRestoresEmpty(t *testing.T) {
	cfg := testConfig(t)
	want, end := history0(t, cfg)
	name := filepath.Join(t.TempDir(), "app.db")
	db := openApp(t, name)
	var l logs
	r := startOn(t, db, cfg, Logger(l.logger()))
	if got := dump(t, name); got != want {
		t.Fatalf("restored\n%s\nwant\n%s", got, want)
	}
	if n := r.c.FullCopies(); n != 0 {
		t.Fatalf("%d full copies", n)
	}
	if !strings.Contains(l.String(), "restored the database") || !strings.Contains(l.String(), "txid="+end.String()) {
		t.Fatalf("logged %q", l.String())
	}
	// The copy is the replica's end but for page 1 (SQLite gives it the
	// schema cookie and the change counter of the new database), which goes
	// up alone.
	syncNow(t, &testReplica{r, db})
	if s := r.Status(); s.Latest.TXID != uint64(end)+1 {
		t.Fatalf("the replica ends at %d after a restore of %s", s.Latest.TXID, end)
	}
	if n := onePage(t, cfg, end+1); n != 1 {
		t.Fatalf("TXID %s holds %d pages, want page 1 alone", end+1, n)
	}
	if _, ok, err := capture.ReadFill(r.name); err != nil || ok {
		t.Fatalf("the mark of the copy is still there: %v", err)
	}
	run(t, db, "INSERT INTO t VALUES ('d')")
	syncNow(t, &testReplica{r, db})
	sameAs(t, cfg, name)
	if n := r.c.FullCopies(); n != 0 {
		t.Fatalf("%d full copies", n)
	}
}

// A new database whose WAL holds frames that the DSN wrote, one transaction
// for each connection the pool opened before Start, holds no data all the
// same: Start restores the replica into it.
func TestStartRestoreDSNFramesInWAL(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	want, end := history0(t, cfg)
	name := filepath.Join(t.TempDir(), "app.db")
	db, err := sqlite.Open(name + "?_pragma=user_version(3)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Each connection after the first writes user_version into the WAL.
	for _, c := range heldConns(t, db, 4) {
		c.Close()
	}
	raw, err := csqlite.Open(name, csqlite.OpenReadOnly|csqlite.OpenNoMutex, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Exec("BEGIN; SELECT 1 FROM sqlite_schema"); err != nil {
		t.Fatal(err)
	}
	h, err := raw.WALHeader()
	raw.Exec("ROLLBACK")
	raw.Close()
	if err != nil || h.MaxFrame == 0 {
		t.Fatalf("no frame in the WAL before Start: %+v %v", h, err)
	}
	r, err := start(ctx, db, cfg.store(), false, cfg.options())
	if err != nil {
		t.Fatal(err)
	}
	if got := dump(t, name); got != want {
		t.Fatalf("restored\n%s\nwant\n%s", got, want)
	}
	if n := r.c.FullCopies(); n != 0 {
		t.Fatalf("%d full copies", n)
	}
	syncNow(t, &testReplica{r, db})
	if r.uploaded() != end+1 || onePage(t, cfg, end+1) != 1 {
		t.Fatalf("the replica ends at %s, want page 1 alone at %s", r.uploaded(), end+1)
	}
	run(t, db, "INSERT INTO t VALUES ('d')")
	syncNow(t, &testReplica{r, db})
	sameAs(t, cfg, name)
}

// onePage is how many pages the level 0 file of txid in the replica holds.
func onePage(t *testing.T, cfg config, txid ltx.TXID) int {
	t.Helper()
	c, path := client(t, cfg)
	body, err := c.Get(context.Background(), levelKey(path, 0, txid, txid), 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	dec := ltx.NewDecoder(body)
	if err := dec.DecodeHeader(); err != nil {
		t.Fatal(err)
	}
	n := 0
	data := make([]byte, dec.Header().PageSize)
	for {
		var ph ltx.PageHeader
		if err := dec.DecodePage(&ph, data); errors.Is(err, io.EOF) {
			return n
		} else if err != nil {
			t.Fatal(err)
		}
		n++
	}
}

// A new database whose DSN sets user_version holds nothing all the same:
// Start restores the replica into it, user_version with it.
func TestStartRestoreDSNUserVersion(t *testing.T) {
	cfg := testConfig(t)
	name0 := filepath.Join(t.TempDir(), "app.db")
	r0 := newReplica(t, name0, cfg)
	run(t, openDB(t, name0), "CREATE TABLE t(x)", "INSERT INTO t VALUES (1)", "PRAGMA user_version=5")
	syncNow(t, r0)
	if err := r0.Close(); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(t.TempDir(), "app.db")
	db, err := sqlite.Open(name + "?_pragma=user_version(3)&_pragma=application_id(7)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r := startOn(t, db, cfg)
	var v, n int
	if err := db.QueryRow("SELECT user_version, (SELECT count(*) FROM t) FROM pragma_user_version").Scan(&v, &n); err != nil || v != 5 || n != 1 {
		t.Fatalf("user_version %d, %d rows, %v: want the replica's 5 and 1", v, n, err)
	}
	if c := r.c.FullCopies(); c != 0 {
		t.Fatalf("%d full copies", c)
	}
}

// The connections open as Start restores see the restored schema, and the
// database is page for page the replica's last state.
func TestStartRestoreCookie(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	want, end := history0(t, cfg)
	name := filepath.Join(t.TempDir(), "app.db")
	db := openApp(t, name)
	cs := heldConns(t, db, 3)
	for _, c := range cs {
		var n int
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&n); err != nil || n != 0 {
			t.Fatalf("schema of the new database: %d %v", n, err)
		}
	}
	r := startOn(t, db, cfg)
	for i, c := range cs {
		var n int
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil || n != 3 {
			t.Fatalf("connection %d open before: %d rows %v", i, n, err)
		}
	}
	if got := dump(t, name); got != want {
		t.Fatalf("restored\n%s\nwant\n%s", got, want)
	}
	// Staged from where the replica ends, at its checksum, with page 1
	// next: a write goes on with no full copy.
	if r.c.TXID() != end+1 || r.c.FullCopies() != 0 {
		t.Fatalf("staging at TXID %s with %d full copies, the replica ends at %s", r.c.TXID(), r.c.FullCopies(), end)
	}
	run(t, db, "INSERT INTO t VALUES ('d')")
	syncNow(t, &testReplica{r, db})
	sameAs(t, cfg, name)
}

// A replica of pages of 8192 bytes restores into a new database of 4096:
// with the page size of the database, uploaded whole, and a warning.
func TestStartRestorePageSize(t *testing.T) {
	cfg := testConfig(t)
	big := cfg
	big.DSN = "_pragma=page_size(8192)"
	want, end := history0(t, big)
	name := filepath.Join(t.TempDir(), "app.db")
	db := openApp(t, name)
	var l logs
	r := startOn(t, db, cfg, Logger(l.logger()))
	var size int
	if err := db.QueryRow("PRAGMA page_size").Scan(&size); err != nil || size != 4096 {
		t.Fatalf("page_size %d %v", size, err)
	}
	if got := dump(t, name); got != want {
		t.Fatalf("restored\n%s\nwant\n%s", got, want)
	}
	if !strings.Contains(l.String(), "level=WARN") || !strings.Contains(l.String(), "8192") || !strings.Contains(l.String(), "4096") {
		t.Fatalf("logged %q", l.String())
	}
	syncNow(t, &testReplica{r, db})
	if s := r.Status(); s.Latest.TXID != uint64(end)+1 {
		t.Fatalf("the replica ends at %d, want the full copy at %d", s.Latest.TXID, end+1)
	}
	sameAs(t, cfg, name)
}

// A write to the new database while the replica is restored for it, by
// another process, makes Start fail and leaves the database as it is.
func TestStartRestoreWriteDuringDownload(t *testing.T) {
	cfg := testConfig(t)
	history0(t, cfg)
	name := filepath.Join(t.TempDir(), "app.db")
	db := openApp(t, name)
	hook := func(o *options) {
		o.restoredHook = func() {
			raw, err := csqlite.Open(name, csqlite.OpenReadWrite|csqlite.OpenNoMutex, "")
			if err != nil {
				t.Error(err)
				return
			}
			defer raw.Close()
			if err := raw.Exec("CREATE TABLE z(x)"); err != nil {
				t.Error(err)
			}
		}
	}
	_, err := start(context.Background(), db, cfg.store(), false, append(cfg.options(), hook))
	if !errors.Is(err, ErrDiverged) {
		t.Fatalf("Start: %v, want ErrDiverged", err)
	}
	var tables string
	if err := db.QueryRow("SELECT group_concat(name) FROM sqlite_schema").Scan(&tables); err != nil || tables != "z" {
		t.Fatalf("tables %q %v", tables, err)
	}
	if matches, _ := filepath.Glob(name + ".*.restoring*"); len(matches) > 0 {
		t.Fatalf("left: %v", matches)
	}
}

// With both empty, the first Sync makes TXID 1.
func TestStartEmptyBoth(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	db := openApp(t, name)
	startOn(t, db, cfg)
	p, err := Sync(context.Background(), db)
	if err != nil || p.TXID != 1 {
		t.Fatalf("Sync: %+v %v", p, err)
	}
}

// A store that cannot be reached fails Start, and nothing is replicated.
func TestStartStoreDown(t *testing.T) {
	cfg := testConfig(t)
	cfg.URL = "s3://bucket/app.db?endpoint=http://127.0.0.1:1&region=us-east-1"
	name := filepath.Join(t.TempDir(), "app.db")
	db := openApp(t, name)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := Start(ctx, db, cfg.store(), cfg.options()...); err == nil {
		t.Fatal("Start with the store down")
	}
	if f := reported(t, name); f == nil || f.Replica != nil {
		t.Fatalf("replicated: %+v", f)
	}
	if _, err := db.Exec("PRAGMA wal_checkpoint"); err != nil {
		t.Fatal(err)
	}
}

// Start twice, another sql.DB of the file, a database in memory, one open
// read-only and one whose connections another package wraps are refused.
func TestStartRefuses(t *testing.T) {
	cfg := testConfig(t)
	ctx := context.Background()
	name := filepath.Join(t.TempDir(), "app.db")
	db := openApp(t, name)
	startOn(t, db, cfg)
	if err := Start(ctx, db, cfg.store(), cfg.options()...); err == nil || !strings.Contains(err.Error(), "replicated already") {
		t.Errorf("Start twice: %v", err)
	}
	if err := Start(ctx, openApp(t, name), cfg.store(), cfg.options()...); err == nil || !strings.Contains(err.Error(), "replicated already") {
		t.Errorf("Start on another sql.DB of the file: %v", err)
	}
	for dsn, want := range map[string]string{
		":memory:": "memory",
		"file:" + filepath.ToSlash(name) + "?mode=ro": "read-only",
	} {
		other, err := sql.Open("sqlite", dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		if err := Start(ctx, other, cfg.store(), cfg.options()...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", dsn, err)
		}
	}
	// A rollback journal: the driver would not see the writes before Start,
	// and the replicator needs WAL.
	rollback, err := sqlite.Open(filepath.Join(t.TempDir(), "r.db") + "?_pragma=journal_mode(delete)")
	if err != nil {
		t.Fatal(err)
	}
	defer rollback.Close()
	if err := Start(ctx, rollback, cfg.store(), cfg.options()...); err == nil || !strings.Contains(err.Error(), "WAL") {
		t.Errorf("a database in rollback journal mode: %v", err)
	}
	var mode string
	if err := rollback.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "delete" {
		t.Errorf("journal mode after Start: %q %v", mode, err)
	}
	c, err := sqlite.NewConnector(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	wrapped := sql.OpenDB(wrapConnector{c})
	defer wrapped.Close()
	if err := Start(ctx, wrapped, cfg.store(), cfg.options()...); err == nil || !strings.Contains(err.Error(), "not a connection of this driver") {
		t.Errorf("a wrapped connector: %v", err)
	}
}

// wrapConnector wraps the connections of a connector, as a package that
// traces calls does.
type wrapConnector struct{ c driver.Connector }

func (w wrapConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := w.c.Connect(ctx)
	return wrapConn{c}, err
}

func (w wrapConnector) Driver() driver.Driver { return w.c.Driver() }

type wrapConn struct{ driver.Conn }

// db.Close uploads the last commit, and the next Start goes on with no
// full copy.
func TestCloseEndsReplication(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	db, err := sqlite.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	startOn(t, db, cfg)
	run(t, db, "CREATE TABLE t(x)", "INSERT INTO t VALUES (1)")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	sameAs(t, cfg, name)
	db = openApp(t, name)
	r := startOn(t, db, cfg)
	run(t, db, "INSERT INTO t VALUES (2)")
	syncNow(t, &testReplica{r, db})
	sameAs(t, cfg, name)
	if n := r.c.FullCopies(); n != 0 {
		t.Fatalf("%d full copies", n)
	}
}

// With a store that does not answer, db.Close returns within its time, says
// how much is left, and the next Start uploads it.
func TestCloseBounded(t *testing.T) {
	was := closeTime
	closeTime = time.Second
	defer func() { closeTime = was }()
	cfg, cnt := countingStore(t, testConfig(t))
	name := filepath.Join(t.TempDir(), "app.db")
	db, err := sqlite.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	startOn(t, db, cfg)
	run(t, db, "CREATE TABLE t(x)", "INSERT INTO t VALUES (1)")
	if _, err := Sync(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	hang := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(hang) }) }
	defer release()
	put := func(string) { <-hang }
	cnt.put.Store(&put)
	run(t, db, "INSERT INTO t VALUES (2)")
	began := time.Now()
	err = db.Close()
	took := time.Since(began)
	if err == nil || !strings.Contains(err.Error(), "bytes staged and not uploaded") {
		t.Fatalf("Close: %v", err)
	}
	if took > closeTime+time.Second {
		t.Fatalf("Close took %v", took)
	}
	release()
	cnt.put.Store(nil)
	db = openApp(t, name)
	r := startOn(t, db, cfg)
	syncNow(t, &testReplica{r, db})
	sameAs(t, cfg, name)
}

// db.Close while a connection holds a write transaction returns within its
// time, and what that transaction commits after is in the replica once the
// next Start ran.
func TestCloseBusyConn(t *testing.T) {
	ctx := context.Background()
	was := closeTime
	closeTime = 2 * time.Second
	defer func() { closeTime = was }()
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	db, err := sqlite.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	startOn(t, db, cfg)
	run(t, db, "CREATE TABLE t(x)", "INSERT INTO t VALUES (1)")
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE; INSERT INTO t VALUES (2)"); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	db.Close()
	if took := time.Since(began); took > closeTime+time.Second {
		t.Fatalf("Close took %v", took)
	}
	if _, err := c.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	c.Close()
	// That commit came after replication ended: a Start of this process
	// fails, and the next process uploads it.
	db = openApp(t, name)
	if err := Start(ctx, db, cfg.store(), cfg.options()...); err == nil || !strings.Contains(err.Error(), "written before replica.Start") {
		t.Fatalf("Start in the process that wrote: %v", err)
	}
	db.Close()
	syncIn(t, name, cfg)
	sameAs(t, cfg, name)
	if got := dump(t, name); !strings.Contains(got, "t 31,32") {
		t.Fatalf("the database holds %q", got)
	}
}

// The environment of the process syncIn starts.
const (
	syncEnvDB  = "REPLICA_TEST_SYNC_DB"
	syncEnvURL = "REPLICA_TEST_SYNC_URL"
)

// syncIn starts a process that opens the database name, starts
// replicating it to cfg's store, syncs and closes it.
func syncIn(t *testing.T, name string, cfg config) {
	t.Helper()
	cr, err := cfg.Credentials.Credentials(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^$")
	cmd.Env = append(os.Environ(), syncEnvDB+"="+name, syncEnvURL+"="+cfg.URL,
		"AWS_ACCESS_KEY_ID="+cr.AccessKeyID, "AWS_SECRET_ACCESS_KEY="+cr.SecretAccessKey, "AWS_SESSION_TOKEN=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the process that syncs: %v\n%s", err, out)
	}
}

// syncHelper is the process of syncIn.
func syncHelper(name, url string) int {
	ctx := context.Background()
	db, err := sqlite.Open(name)
	if err != nil {
		fmt.Println(err)
		return 1
	}
	defer db.Close()
	if err := Start(ctx, db, Store{URL: url, AllowHTTP: true}, SingleWriter()); err != nil {
		fmt.Println(err)
		return 1
	}
	if _, err := Sync(ctx, db); err != nil {
		fmt.Println(err)
		return 1
	}
	if err := db.Close(); err != nil {
		fmt.Println(err)
		return 1
	}
	return 0
}

// Another sql.DB of the file closes, and replication goes on.
func TestOtherDBCloseKeeps(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	db := openApp(t, name)
	startOn(t, db, cfg)
	other, err := sql.Open("sqlite", name)
	if err != nil {
		t.Fatal(err)
	}
	run(t, other, "CREATE TABLE t(x)", "INSERT INTO t VALUES (1)")
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	run(t, db, "INSERT INTO t VALUES (2)")
	if _, err := Sync(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	if s, err := Status(db); err != nil || s.Err != nil {
		t.Fatalf("Status: %+v %v", s, err)
	}
	sameAs(t, cfg, name)
}

// moveAway moves the database name and what is beside it to
// name.before*, as the docs say to before a rollback.
func moveAway(t *testing.T, name string) {
	t.Helper()
	for _, s := range []string{"", "-wal", "-shm", "-replica"} {
		if err := os.Rename(name+s, name+".before"+s); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

// rollbackHistory writes A, notes the time, writes B, and closes: it
// returns the database, the time between, and the TXID the replica ends at.
func rollbackHistory(t *testing.T, cfg config) (string, time.Time, ltx.TXID) {
	t.Helper()
	name := filepath.Join(t.TempDir(), "app.db")
	db, err := sqlite.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	startOn(t, db, cfg)
	run(t, db, "CREATE TABLE t(x)", "INSERT INTO t VALUES ('A')")
	if _, err := Sync(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	between := time.Now()
	time.Sleep(5 * time.Millisecond)
	run(t, db, "INSERT INTO t VALUES ('B')")
	p, err := Sync(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return name, between, ltx.TXID(p.TXID)
}

// rows is the x of the rows of t, in order.
func rows(t *testing.T, name string) string {
	t.Helper()
	db := openDB(t, name)
	defer db.Close()
	var s string
	if err := db.QueryRow("SELECT group_concat(x, ',') FROM (SELECT x FROM t ORDER BY rowid)").Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// A rollback: stop, move the database away, Restore to a time, start as
// usual. Start uploads the restored database as the replica's next state,
// once, with no option.
func TestRollback(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	name, between, end := rollbackHistory(t, cfg)
	moveAway(t, name)
	p, err := Restore(ctx, name, cfg.store(), At(between))
	if err != nil {
		t.Fatal(err)
	}
	if p.TXID >= uint64(end) {
		t.Fatalf("restored TXID %d, the replica ends at %s", p.TXID, end)
	}
	if _, ok, err := capture.ReadMark(name); err != nil || !ok {
		t.Fatalf("no mark after a restore to an earlier state: %v", err)
	}
	db := openApp(t, name)
	r := startOn(t, db, cfg)
	syncNow(t, &testReplica{r, db})
	if s := r.Status(); s.Latest.TXID != uint64(end)+1 {
		t.Fatalf("the replica ends at %d, want %s+1", s.Latest.TXID, end)
	}
	if _, ok, err := capture.ReadMark(name); err != nil || ok {
		t.Fatalf("the mark is still there: %v", err)
	}
	out, _ := restoreTo(t, cfg, restoreAt{})
	if got := rows(t, out); got != "A" {
		t.Fatalf("the replica's latest state holds %q, want A", got)
	}
	// What was moved away is as it was.
	if got := rows(t, name+".before"); got != "A,B" {
		t.Fatalf("the database moved away holds %q", got)
	}

	// The next start goes on.
	db.Close()
	db = openApp(t, name)
	r = startOn(t, db, cfg)
	run(t, db, "INSERT INTO t VALUES ('C')")
	syncNow(t, &testReplica{r, db})
	if n := r.c.FullCopies(); n != 0 {
		t.Fatalf("%d full copies on the start after the rollback", n)
	}
	sameAs(t, cfg, name)
}

// A replica another machine wrote to after a restore to an earlier state
// fails Start with ErrDiverged: nothing is uploaded, and the mark stays.
func TestRollbackReplicaMoved(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	name, between, _ := rollbackHistory(t, cfg)
	// The old machine: a copy of the database and its staging folder.
	old := filepath.Join(t.TempDir(), "app.db")
	if err := os.CopyFS(old+"-replica", os.DirFS(name+"-replica")); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, b, 0o644); err != nil {
		t.Fatal(err)
	}
	moveAway(t, name)
	if _, err := Restore(ctx, name, cfg.store(), At(between)); err != nil {
		t.Fatal(err)
	}
	r := newReplica(t, old, cfg)
	run(t, openDB(t, old), "INSERT INTO t VALUES ('old')")
	syncNow(t, r)
	moved := r.uploaded()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	db := openApp(t, name)
	err = Start(ctx, db, cfg.store(), cfg.options()...)
	if !errors.Is(err, ErrDiverged) || !strings.Contains(err.Error(), "moved on") {
		t.Fatalf("Start: %v, want ErrDiverged", err)
	}
	if _, ok, err := capture.ReadMark(name); err != nil || !ok {
		t.Fatalf("the mark is gone: %v", err)
	}
	if out, txid := restoreTo(t, cfg, restoreAt{}); txid != uint64(moved) || rows(t, out) != "A,B,old" {
		t.Fatalf("the replica ends at %d with %q, want %s", txid, rows(t, out), moved)
	}
}

// A restore to the latest state leaves no mark: Start goes on with no full
// copy.
func TestRestoreLatestNoMark(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	name, _, end := rollbackHistory(t, cfg)
	moveAway(t, name)
	p, err := Restore(ctx, name, cfg.store())
	if err != nil || p.TXID != uint64(end) || p.Time.IsZero() {
		t.Fatalf("Restore: %+v %v", p, err)
	}
	if _, ok, err := capture.ReadMark(name); err != nil || ok {
		t.Fatalf("a mark after a restore to the latest state: %v", err)
	}
	db := openApp(t, name)
	r := startOn(t, db, cfg)
	syncNow(t, &testReplica{r, db})
	if r.c.FullCopies() != 0 || r.uploaded() != end {
		t.Fatalf("%d full copies, the replica at %s", r.c.FullCopies(), r.uploaded())
	}
}

// RestoreFile makes a copy with nothing beside it, never over a file, and
// a copy of an earlier state never takes the replica over.
func TestRestoreFileNoStaging(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	_, points := history(t, cfg)
	out := filepath.Join(t.TempDir(), "copy.db")
	p, err := RestoreFile(ctx, out, cfg.store(), AtTXID(points[1].txid))
	if err != nil || p.TXID != points[1].txid {
		t.Fatalf("RestoreFile: %+v %v", p, err)
	}
	if dump(t, out) != points[1].dump {
		t.Fatal("RestoreFile restored another state")
	}
	if _, err := os.Stat(out + "-replica"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a staging folder beside the copy: %v", err)
	}
	before, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RestoreFile(ctx, out, cfg.store()); err == nil {
		t.Fatal("RestoreFile over a file")
	}
	if after, _ := os.ReadFile(out); !bytes.Equal(before, after) {
		t.Fatal("RestoreFile wrote over a file")
	}
	db := openApp(t, out)
	if err := Start(ctx, db, cfg.store(), cfg.options()...); !errors.Is(err, ErrDiverged) {
		t.Fatalf("Start on a copy of an earlier state: %v, want ErrDiverged", err)
	}
}

// A database put in place by hand is taken by Replace: the replica ends at
// a full copy of it, and Start goes on from there.
func TestReplace(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	_, end := history0(t, cfg)
	name := filepath.Join(t.TempDir(), "app.db")
	setUp(t, name, "INSERT INTO t VALUES (7)")
	db, err := sqlite.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := Replace(ctx, db, cfg.store(), cfg.options()...); err != nil {
		t.Fatal(err)
	}
	p, err := Sync(ctx, db)
	if err != nil || p.TXID != uint64(end)+1 {
		t.Fatalf("Sync: %+v %v, want TXID %s+1", p, err, end)
	}
	sameAs(t, cfg, name)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openApp(t, name)
	r := startOn(t, db, cfg)
	run(t, db, "INSERT INTO t VALUES (8)")
	syncNow(t, &testReplica{r, db})
	sameAs(t, cfg, name)
	if n := r.c.FullCopies(); n != 0 {
		t.Fatalf("%d full copies after Replace", n)
	}
}

// Verify restores the latest state and leaves nothing, and fails on a
// replica that does not restore.
func TestVerify(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	_, points := history(t, cfg)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	p, err := Verify(ctx, cfg.store())
	if err != nil || p.TXID != points[len(points)-1].txid {
		t.Fatalf("Verify: %+v %v", p, err)
	}
	if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
		t.Fatalf("left in the temporary folder: %v", entries)
	}
	c, path := client(t, cfg)
	if err := c.Delete(ctx, levelKey(path, 0, ltx.TXID(points[2].txid), ltx.TXID(points[2].txid))); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(ctx, cfg.store()); err == nil {
		t.Fatal("Verify of a replica with a file missing")
	}
	if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
		t.Fatalf("left in the temporary folder: %v", entries)
	}
}

// Sync and Status of a database not replicated say to call Start.
func TestSyncStatusNotStarted(t *testing.T) {
	db := openApp(t, filepath.Join(t.TempDir(), "app.db"))
	if _, err := Sync(context.Background(), db); err == nil || !strings.Contains(err.Error(), "replica.Start") {
		t.Errorf("Sync: %v", err)
	}
	if _, err := Status(db); err == nil || !strings.Contains(err.Error(), "replica.Start") {
		t.Errorf("Status: %v", err)
	}
}

// Without Logger, the errors of the background go to slog.Default.
func TestErrorsToDefaultLogger(t *testing.T) {
	cfg, cnt := countingStore(t, testConfig(t))
	var l logs
	was := slog.Default()
	slog.SetDefault(l.logger())
	defer slog.SetDefault(was)
	name := filepath.Join(t.TempDir(), "app.db")
	db := openApp(t, name)
	if err := Start(context.Background(), db, cfg.store(), SyncInterval(10*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	cnt.down.Store(1)
	run(t, db, "CREATE TABLE t(x)")
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(l.String(), "level=ERROR"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("nothing logged: %q", l.String())
		}
	}
	cnt.down.Store(0)
}

// Lag grows while the store is down and is 0 once it caught up, and Err is
// under ErrStagingFull while staging is stopped.
func TestStatusLag(t *testing.T) {
	cfg, cnt := countingStore(t, testConfig(t))
	cfg.StagingLimit = 1
	name := filepath.Join(t.TempDir(), "app.db")
	db := openApp(t, name)
	r := startOn(t, db, cfg)
	run(t, db, "CREATE TABLE t(x)")
	syncNow(t, &testReplica{r, db})
	if s, err := Status(db); err != nil || s.Lag != 0 || s.Err != nil {
		t.Fatalf("Status: %+v %v", s, err)
	}
	cnt.down.Store(1)
	run(t, db, "INSERT INTO t VALUES (1)")
	if err := r.Sync(context.Background()); err == nil {
		t.Fatal("Sync with the store down")
	}
	time.Sleep(20 * time.Millisecond)
	s, err := Status(db)
	if err != nil || s.Lag < 20*time.Millisecond || s.Pending == 0 || s.Err == nil {
		t.Fatalf("Status with the store down: %+v %v", s, err)
	}
	time.Sleep(20 * time.Millisecond)
	if s2, _ := Status(db); s2.Lag <= s.Lag {
		t.Fatalf("Lag %v, then %v", s.Lag, s2.Lag)
	}
	run(t, db, "INSERT INTO t VALUES (2)")
	if err := r.c.Sync(context.Background()); !errors.Is(err, capture.ErrStagingFull) {
		t.Fatalf("staging past the limit: %v", err)
	}
	if s, _ := Status(db); !errors.Is(s.Err, ErrStagingFull) {
		t.Fatalf("Err %v, want ErrStagingFull", s.Err)
	}
	// sqlite.Stats says the same.
	if f := reported(t, name); f == nil || f.Replica == nil || f.Replica.LagTime <= 0 || f.Replica.PendingBytes == 0 ||
		!strings.Contains(f.Replica.Error, "StagingLimit") {
		t.Fatalf("sqlite.Stats with the store down: %+v", f)
	}
	cnt.down.Store(0)
	syncNow(t, &testReplica{r, db})
	if s, err := Status(db); err != nil || s.Lag != 0 || s.Pending != 0 || s.Err != nil {
		t.Fatalf("Status once caught up: %+v %v", s, err)
	}
	sameAs(t, cfg, name)
}

// An empty URL is an error that says how to run without replication, and
// plain http needs AllowHTTP only for a host other than this machine.
func TestStoreURL(t *testing.T) {
	if _, _, err := (Store{}).client(); err == nil || !strings.Contains(err.Error(), "leave out replica.Start") {
		t.Errorf("an empty URL: %v", err)
	}
	for _, host := range []string{"localhost:9000", "127.0.0.1:9000", "[::1]:9000"} {
		if _, _, err := (Store{URL: "s3://bucket/p?endpoint=http://" + host}).client(); err != nil {
			t.Errorf("%s: %v", host, err)
		}
	}
	if _, _, err := (Store{URL: "s3://bucket/p?endpoint=http://minio:9000"}).client(); err == nil || !strings.Contains(err.Error(), "AllowHTTP") {
		t.Errorf("http on another host: %v", err)
	}
	if _, _, err := (Store{URL: "s3://bucket/p?endpoint=http://minio:9000", AllowHTTP: true}).client(); err != nil {
		t.Errorf("http on another host with AllowHTTP: %v", err)
	}
}

// What a restore killed on the way leaves beside the database goes at the
// next Start: the files of its own names only.
func TestStartDropsRestoreLeftovers(t *testing.T) {
	cfg := testConfig(t)
	name := filepath.Join(t.TempDir(), "app.db")
	ours := []string{name + ".0123456789abcdef.restoring", name + ".0123456789abcdef.restoring.ltx"}
	others := []string{name + ".notours.restoring", name + ".0123456789abcdef.restored", filepath.Join(filepath.Dir(name), "other.db.0123456789abcdef.restoring")}
	for _, f := range append(ours, others...) {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	db := openApp(t, name)
	startOn(t, db, cfg)
	for _, f := range ours {
		if _, err := os.Stat(f); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there: %v", f, err)
		}
	}
	for _, f := range others {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

// Replace refuses a database with no table in the place of a replica that
// holds one: most likely a database made again by mistake.
func TestReplaceRefusesNoTables(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	want, end := history0(t, cfg)
	name := filepath.Join(t.TempDir(), "app.db")
	outside(t, name, "PRAGMA user_version=1", "CREATE VIEW v AS SELECT 1")
	db := openApp(t, name)
	err := Replace(ctx, db, cfg.store(), cfg.options()...)
	if err == nil || !strings.Contains(err.Error(), "no table") {
		t.Fatalf("Replace with no table: %v", err)
	}
	c, path := client(t, cfg)
	files, err := listRemote(ctx, c, path)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := readEnd(ctx, c, files); err != nil || got.txid != end {
		t.Fatalf("the replica ends at %s %v, want %s", got.txid, err, end)
	}
	out, _ := restoreTo(t, cfg, restoreAt{})
	if dump(t, out) != want {
		t.Fatal("the replica changed")
	}
}
