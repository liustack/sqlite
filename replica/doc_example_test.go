// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replica_test

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/liustack/sqlite"
	"github.com/liustack/sqlite/internal/csqlite"
	"github.com/liustack/sqlite/replica"
	"github.com/liustack/sqlite/replica/internal/s3test"
)

// The examples of docs/replication.md, each run by a test below.
// TestDocExamples checks that each Go block of the doc is in this file as
// it is.

// docStore is the test store as the docs reach theirs: a URL of a path of
// its own, and the credentials in the environment. The test runs in a
// folder of its own, the "machine", where app.db is.
func docStore(t *testing.T) (url string, store replica.Store) {
	t.Helper()
	cfg, prefix := s3test.Store(t)
	c, err := cfg.Credentials.Credentials(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", c.AccessKeyID)
	t.Setenv("AWS_SECRET_ACCESS_KEY", c.SecretAccessKey)
	t.Setenv("AWS_SESSION_TOKEN", c.SessionToken)
	url = fmt.Sprintf("s3://%s/%sapp.db?endpoint=%s&region=%s", cfg.Bucket, prefix, queryEscape(cfg.Endpoint), cfg.Region)
	if !strings.HasPrefix(cfg.Endpoint, "http://127.0.0.1") {
		t.Skip("the examples run against a store on this machine")
	}
	machine(t)
	return url, replica.Store{URL: url}
}

func queryEscape(s string) string { return url.QueryEscape(s) }

// machine moves the test to a folder of its own, a machine with no
// database yet.
func machine(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
}

// runApp is the start of the docs, then work.
func runApp(ctx context.Context, url string, work func(db *sql.DB) error) error {
	db, err := sqlite.Open("app.db")
	if err != nil {
		return err
	}
	defer db.Close()
	if err := replica.Start(ctx, db, replica.Store{URL: url}); err != nil {
		return err
	}
	return work(db)
}

// runSQLApp is the start of the docs with database/sql, then work.
func runSQLApp(ctx context.Context, url string, work func(db *sql.DB) error) error {
	db, err := sql.Open("sqlite", "app.db")
	if err != nil {
		return err
	}
	defer db.Close()
	if err := sqlite.OptimizePool(db); err != nil { // optional: the pool of sqlite.Open
		return err
	}
	if err := replica.Start(ctx, db, replica.Store{URL: url}); err != nil {
		return err
	}
	return work(db)
}

// write inserts into t and waits for the store, as a request whose write
// must not be lost would.
func write(ctx context.Context, db *sql.DB, x string) (replica.Point, error) {
	if _, err := db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS t(x); INSERT INTO t VALUES (?)", x); err != nil {
		return replica.Point{}, err
	}
	p, err := replica.Sync(ctx, db)
	return p, err
}

// rowsOf is the x of the rows of t in the database name, in order.
func rowsOf(t *testing.T, name string) string {
	t.Helper()
	db, err := sql.Open("sqlite", name)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var s string
	if err := db.QueryRow("SELECT group_concat(x, ',') FROM (SELECT x FROM t ORDER BY rowid)").Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// The start, its sql.Open twin, and a new machine that runs the same lines.
func TestDocStart(t *testing.T) {
	ctx := t.Context()
	url, _ := docStore(t)
	err := runApp(ctx, url, func(db *sql.DB) error {
		p, err := write(ctx, db, "a")
		if err == nil && p.TXID == 0 {
			err = errors.New("no TXID")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	machine(t)
	err = runSQLApp(ctx, url, func(db *sql.DB) error {
		_, err := write(ctx, db, "b")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := rowsOf(t, "app.db"); got != "a,b" {
		t.Fatalf("the new machine has %q", got)
	}
}

// Status gives a replica.State.
var _ func(*sql.DB) (replica.State, error) = replica.Status

// health is the health check of the docs.
func health(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, err := replica.Status(db)
		if err != nil || s.Err != nil || s.Lag > time.Minute {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}
}

// The health check answers 200 while replication keeps up, and the
// shutdown uploads the last write.
func TestDocHealthShutdown(t *testing.T) {
	ctx := t.Context()
	url, store := docStore(t)
	err := runApp(ctx, url, func(db *sql.DB) error {
		rec := httptest.NewRecorder()
		health(db)(rec, httptest.NewRequest("GET", "/health", nil))
		if rec.Code != http.StatusOK {
			return fmt.Errorf("health: %d", rec.Code)
		}
		srv := &http.Server{}
		if _, err := db.ExecContext(ctx, "CREATE TABLE t(x); INSERT INTO t VALUES ('last')"); err != nil {
			return err
		}
		srv.Shutdown(ctx) // stop taking requests first
		db.Close()        // replication ends with it, uploading what is left
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := replica.RestoreFile(ctx, "copy.db", store); err != nil {
		t.Fatal(err)
	}
	if got := rowsOf(t, "copy.db"); got != "last" {
		t.Fatalf("the replica holds %q", got)
	}
}

// before is the look at an earlier state of the docs.
func before(ctx context.Context, store replica.Store, t time.Time) (replica.Point, error) {
	p, err := replica.RestoreFile(ctx, "before.db", store, replica.At(t))
	return p, err
}

// A copy of the state before a bad write, which a Start refuses: the
// database only goes forward.
func TestDocBefore(t *testing.T) {
	ctx := t.Context()
	url, store := docStore(t)
	var at time.Time
	err := runApp(ctx, url, func(db *sql.DB) error {
		if _, err := write(ctx, db, "good"); err != nil {
			return err
		}
		time.Sleep(5 * time.Millisecond)
		at = time.Now()
		time.Sleep(5 * time.Millisecond)
		_, err := write(ctx, db, "bad")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := before(ctx, store, at); err != nil {
		t.Fatal(err)
	}
	if got := rowsOf(t, "before.db"); got != "good" {
		t.Fatalf("the copy holds %q", got)
	}
	if got := rowsOf(t, "app.db"); got != "good,bad" {
		t.Fatalf("the database holds %q", got)
	}
}

// verify is the check of the docs.
func verify(ctx context.Context, store replica.Store) (replica.Point, error) {
	p, err := replica.Verify(ctx, store)
	return p, err
}

// removeLocal is the replacing of the local database of the docs.
func removeLocal(ctx context.Context, store replica.Store) (string, error) {
	movedTo, err := replica.RemoveLocal(ctx, "app.db", store)
	return movedTo, err
}

// Verify restores the latest state. A database put in place by hand is
// refused by Start, and RemoveLocal moves it aside, as the replica does not
// hold it: the next Start restores the replica.
func TestDocVerifyRemoveLocal(t *testing.T) {
	ctx := t.Context()
	url, store := docStore(t)
	var last replica.Point
	err := runApp(ctx, url, func(db *sql.DB) error {
		var err error
		last, err = write(ctx, db, "a")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if p, err := verify(ctx, store); err != nil || p.TXID != last.TXID {
		t.Fatalf("Verify: %+v %v, want TXID %d", p, err, last.TXID)
	}
	machine(t)
	// Put in place by hand: by another program, as a write of this one
	// through the driver would make Start fail.
	byHand, err := csqlite.Open("app.db", csqlite.OpenReadWrite|csqlite.OpenCreate|csqlite.OpenNoMutex, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := byHand.Exec("PRAGMA journal_mode=WAL; CREATE TABLE t(x); INSERT INTO t VALUES ('by hand')"); err != nil {
		t.Fatal(err)
	}
	byHand.Close()
	if err := runApp(ctx, url, func(*sql.DB) error { return nil }); !errors.Is(err, replica.ErrDiverged) {
		t.Fatalf("Start: %v, want ErrDiverged", err)
	}
	movedTo, err := removeLocal(ctx, store)
	if err != nil || movedTo == "" {
		t.Fatalf("RemoveLocal: %q %v", movedTo, err)
	}
	if got := rowsOf(t, filepath.Join(movedTo, "app.db")); got != "by hand" {
		t.Fatalf("moved aside: %q", got)
	}
	if err := runApp(ctx, url, func(*sql.DB) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := rowsOf(t, "app.db"); got != "a" {
		t.Fatalf("restored %q", got)
	}
}

// several is the example of several databases.
func several(ctx context.Context, urlOf func(name string) string) error {
	for _, name := range []string{"app.db", "events.db"} {
		db, err := sqlite.Open(name)
		if err != nil {
			return err
		}
		defer db.Close()
		if err := replica.Start(ctx, db, replica.Store{URL: urlOf(name)}); err != nil {
			return err
		}
	}
	return nil
}

// Several databases, each with a replica of its own.
func TestDocSeveral(t *testing.T) {
	ctx := t.Context()
	url, _ := docStore(t)
	// Each file at a path of its own beside app.db.
	urlOf := func(name string) string { return strings.Replace(url, "/app.db?", "/"+name+"?", 1) }
	if err := several(ctx, urlOf); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"app.db", "events.db"} {
		if _, err := replica.Verify(ctx, replica.Store{URL: urlOf(name)}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// goBlocks are the Go blocks of the markdown file path, each a list of its
// lines trimmed, without the empty ones.
func goBlocks(t *testing.T, path string) [][]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var blocks [][]string
	var block []string
	in := false
	s := bufio.NewScanner(bytes.NewReader(data))
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		switch {
		case !in && line == "```go":
			in, block = true, nil
		case in && line == "```":
			in = false
			blocks = append(blocks, block)
		case in && line != "":
			block = append(block, line)
		}
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	return blocks
}

// code is line without its comment, or "" for a line that is a comment.
func code(line string) string {
	if strings.HasPrefix(line, "//") {
		return ""
	}
	if i := strings.Index(line, " //"); i >= 0 {
		return line[:i]
	}
	return line
}

// Each Go block of docs/replication.md is in this file as it is, with its
// comments, so that each example of the doc is one that a test runs. The
// blocks of the Chinese doc are the same code, with their comments
// translated.
func TestDocExamples(t *testing.T) {
	blocks := goBlocks(t, filepath.Join("..", "docs", "replication.md"))
	if len(blocks) == 0 {
		t.Fatal("docs/replication.md has no Go block")
	}
	src, err := os.ReadFile("doc_example_test.go")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(string(src), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	for _, b := range blocks {
		found := false
		for i := range lines {
			if i+len(b) <= len(lines) && slices.Equal(lines[i:i+len(b)], b) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("this block of docs/replication.md is not in doc_example_test.go as it is:\n%s", strings.Join(b, "\n"))
		}
	}
	zh := goBlocks(t, filepath.Join("..", "docs", "replication.zh-CN.md"))
	if len(zh) != len(blocks) {
		t.Fatalf("docs/replication.zh-CN.md has %d Go blocks, docs/replication.md %d", len(zh), len(blocks))
	}
	for i := range blocks {
		var en, cn []string
		for _, l := range blocks[i] {
			if c := code(l); c != "" {
				en = append(en, c)
			}
		}
		for _, l := range zh[i] {
			if c := code(l); c != "" {
				cn = append(cn, c)
			}
		}
		if !slices.Equal(en, cn) {
			t.Errorf("Go block %d of docs/replication.zh-CN.md is not the code of docs/replication.md:\n%s", i+1, strings.Join(cn, "\n"))
		}
	}
}

// The events of replication go to the log of the program in one line.
func TestDocOnEvent(t *testing.T) {
	ctx := t.Context()
	_, store := docStore(t)
	var b bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&b, nil)))
	defer slog.SetDefault(was)
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	replica.Start(ctx, db, store, replica.OnEvent(func(e replica.Event) {
		slog.Info("replica", "event", e)
	}))
	if s, err := replica.Status(db); err != nil || s.Phase != replica.PhaseReplicating {
		t.Fatalf("Status: %+v %v", s, err)
	}
}

// startLeased is the Start of the docs with a lease.
func startLeased(ctx context.Context, db *sql.DB, store replica.Store) error {
	if err := replica.Start(ctx, db, store, replica.Lease()); err != nil {
		return err
	}
	return nil
}

// waitingPage is the health page of the docs that says Start waits for the
// lease.
func waitingPage(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, _ := replica.Status(db)
		if s.Phase == replica.PhaseWaitingLease {
			fmt.Fprintf(w, "waiting for the lease of %s, renewed %s ago", s.Lease.Holder, s.Lease.Renewed)
		}
	}
}

// A second machine waits for the lease, its page says for whom, and it
// takes over once the first closes.
func TestDocLease(t *testing.T) {
	ctx := t.Context()
	_, store := docStore(t)
	a, err := sqlite.Open("a.db")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := startLeased(ctx, a, store); err != nil {
		t.Fatal(err)
	}
	b, err := sqlite.Open("b.db")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	started := make(chan error, 1)
	go func() { started <- startLeased(ctx, b, store) }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		rec := httptest.NewRecorder()
		waitingPage(b)(rec, httptest.NewRequest("GET", "/health", nil))
		if strings.HasPrefix(rec.Body.String(), "waiting for the lease of ") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the page does not say Start waits for the lease")
		}
	}
	a.Close()
	select {
	case err := <-started:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not take over once the other machine closed")
	}
}
