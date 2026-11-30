// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liustack/sqlite"
)

// The tests of this file run the queue in processes of their own, which
// they kill. The process runs this test binary with QUEUE_TEST_HELPER
// naming one of helpers, and QUEUE_TEST_DB the database file.
const (
	helperEnv = "QUEUE_TEST_HELPER"
	dbEnv     = "QUEUE_TEST_DB"
)

func TestMain(m *testing.M) {
	if name := os.Getenv(helperEnv); name != "" {
		os.Exit(runHelper(name, os.Getenv(dbEnv)))
	}
	os.Exit(m.Run())
}

// say writes a line to the standard output, which the test reads. A line
// is one write, so that the lines of goroutines do not mix.
var sayMu sync.Mutex

func say(format string, args ...any) {
	sayMu.Lock()
	defer sayMu.Unlock()
	fmt.Fprintf(os.Stdout, format+"\n", args...)
}

func envInt(name string) int {
	n, _ := strconv.Atoi(os.Getenv(name))
	return n
}

var helpers = map[string]func(ctx context.Context, q *Queue) int{
	"crash":   crashHelper,
	"hold":    holdHelper,
	"publish": publishHelper,
	"busy":    busyHelper,
}

func runHelper(name, path string) int {
	h := helpers[name]
	if h == nil {
		say("no helper %q", name)
		return 1
	}
	// As the docs open a database.
	db, err := sqlite.Open("file:" + filepath.ToSlash(path))
	if err != nil {
		say("error %v", err)
		return 1
	}
	defer db.Close()
	ctx := context.Background()
	q, err := New(ctx, db, "jobs")
	if err != nil {
		say("error %v", err)
		return 1
	}
	return h(ctx, q)
}

// crashHelper consumes with holds of 100ms. Its handler says "taken N", N
// the attempt, and exits the process. When no message comes for a second,
// it says "idle". QUEUE_TEST_ATTEMPTS sets MaxAttempts.
func crashHelper(ctx context.Context, q *Queue) int {
	opts := []ConsumeOption{timed(func(t *timing) { t.lease, t.renew = 100*time.Millisecond, 30*time.Millisecond })}
	if n := envInt("QUEUE_TEST_ATTEMPTS"); n > 0 {
		opts = append(opts, MaxAttempts(n))
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	err := q.Consume(ctx, func(ctx context.Context, m *Message) error {
		say("taken %d", m.Attempt)
		os.Exit(3)
		return nil
	}, opts...)
	if err != nil {
		say("error %v", err)
		return 1
	}
	say("idle")
	return 0
}

// holdHelper consumes with holds of 500ms. Its handler says "taken" and
// waits until the process is killed.
func holdHelper(ctx context.Context, q *Queue) int {
	err := q.Consume(ctx, func(ctx context.Context, m *Message) error {
		say("taken")
		select {}
	}, timed(func(t *timing) { t.lease, t.renew = 500*time.Millisecond, 150*time.Millisecond }))
	say("error %v", err)
	return 1
}

// publishHelper publishes from 8 goroutines until it is killed, each
// message with a body of its own: alone with Publish, or with PublishTx in
// a transaction that also inserts the body into the table orders. It says
// "published B" once Publish, or the commit, returned. Meanwhile a Consume
// of 4 workers says "handled B" before its handler returns nil, and fails
// one message in four.
func publishHelper(ctx context.Context, q *Queue) int {
	failed := make(chan error, 1)
	fail := func(err error) {
		select {
		case failed <- err:
		default:
		}
	}
	go func() {
		err := q.Consume(ctx, func(ctx context.Context, m *Message) error {
			if rand.IntN(4) == 0 {
				return errors.New("fails")
			}
			say("handled %s", m.Body)
			return nil
		}, Workers(4), timed(func(t *timing) { t.backoff = func(int) time.Duration { return 10 * time.Millisecond } }))
		fail(fmt.Errorf("Consume returned %v", err))
	}()
	say("ready")
	for g := range 8 {
		go func() {
			for i := 0; ; i++ {
				body := fmt.Sprintf("%d-%d-%d", os.Getpid(), g, i)
				if i%2 == 0 {
					if err := q.Publish(ctx, []byte(body)); err != nil {
						fail(err)
						return
					}
					say("published %s", body)
					continue
				}
				tx, err := q.db.BeginTx(ctx, nil)
				if err != nil {
					fail(err)
					return
				}
				if _, err := tx.Exec(`INSERT INTO orders (body) VALUES (?)`, body); err != nil {
					fail(err)
					return
				}
				if err := q.PublishTx(ctx, tx, []byte(body)); err != nil {
					fail(err)
					return
				}
				if err := tx.Commit(); err != nil {
					fail(err)
					return
				}
				say("published %s tx", body)
			}
		}()
	}
	say("error %v", <-failed)
	return 1
}

// busyHelper runs for QUEUE_TEST_RUN milliseconds what a program that uses
// the queue does: 4 goroutines publish, 2 publish in a transaction that
// also writes a row of the program, 2 write rows of the program alone, and
// a Consume of 8 workers handles the messages, each with a write of the
// program. It says "published B" and "handled B", "error E" for each error
// of any of them, and "done" once it stopped.
func busyHelper(ctx context.Context, q *Queue) int {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(envInt("QUEUE_TEST_RUN"))*time.Millisecond)
	defer cancel()
	var errs atomic.Int64
	fail := func(err error) {
		// Once the run ends, a call cut short by its end, or a transaction
		// database/sql rolled back for it, is no error.
		if ctx.Err() != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, sql.ErrTxDone)) {
			return
		}
		errs.Add(1)
		say("error %v", err)
	}
	db := q.db
	var wg sync.WaitGroup
	wg.Go(func() {
		err := q.Consume(ctx, func(ctx context.Context, m *Message) error {
			if _, err := db.Exec(`UPDATE counts SET n = n + 1 WHERE name = 'handled'`); err != nil {
				fail(err)
				return err
			}
			say("handled %s", m.Body)
			return nil
		}, Workers(8))
		if err != nil {
			fail(err)
		}
	})
	pid := os.Getpid()
	for g := range 4 {
		wg.Go(func() {
			for i := 0; ctx.Err() == nil; i++ {
				body := fmt.Sprintf("%d-p%d-%d", pid, g, i)
				if err := q.Publish(ctx, []byte(body)); err != nil {
					fail(err)
					continue
				}
				say("published %s", body)
			}
		})
	}
	for g := range 2 {
		wg.Go(func() {
			for i := 0; ctx.Err() == nil; i++ {
				body := fmt.Sprintf("%d-t%d-%d", pid, g, i)
				err := func() error {
					tx, err := db.BeginTx(ctx, nil)
					if err != nil {
						return err
					}
					defer tx.Rollback()
					if _, err := tx.Exec(`INSERT INTO orders (body) VALUES (?)`, body); err != nil {
						return err
					}
					if err := q.PublishTx(ctx, tx, []byte(body)); err != nil {
						return err
					}
					return tx.Commit()
				}()
				if err != nil {
					fail(err)
					continue
				}
				say("published %s", body)
			}
		})
	}
	for range 2 {
		wg.Go(func() {
			for ctx.Err() == nil {
				if _, err := db.ExecContext(ctx, `UPDATE counts SET n = n + 1 WHERE name = 'written'`); err != nil {
					fail(err)
				}
			}
		})
	}
	wg.Wait()
	say("done")
	if errs.Load() > 0 {
		return 1
	}
	return 0
}

// helper is a process that runs a helper.
type helper struct {
	cmd *exec.Cmd
	// read is closed once its output is read to the end, which is when the
	// process ended. exec.Cmd.Wait closes the pipe: it must come after.
	read chan struct{}

	mu   sync.Mutex
	more *sync.Cond
	said []string
	eof  bool
}

// startHelper starts the helper name on the database file path, with the
// environment variables env more.
func startHelper(t *testing.T, name, path string, env ...string) *helper {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^$")
	cmd.Env = append(append(os.Environ(), helperEnv+"="+name, dbEnv+"="+path), env...)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h := &helper{cmd: cmd, read: make(chan struct{})}
	h.more = sync.NewCond(&h.mu)
	go func() {
		defer close(h.read)
		r := bufio.NewReader(out)
		for {
			// A line cut by a kill has no end, and is left out.
			line, err := r.ReadString('\n')
			h.mu.Lock()
			if err == nil {
				h.said = append(h.said, strings.TrimSuffix(line, "\n"))
			} else {
				h.eof = true
			}
			h.more.Broadcast()
			h.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		cmd.Process.Kill()
		h.wait()
	})
	return h
}

// waitFor waits until the helper said n lines that start with prefix,
// failing the test if it ends first or it takes 30 seconds.
func (h *helper) waitFor(t *testing.T, prefix string, n int) {
	t.Helper()
	late := false
	timer := time.AfterFunc(30*time.Second, func() {
		h.mu.Lock()
		late = true
		h.more.Broadcast()
		h.mu.Unlock()
	})
	defer timer.Stop()
	h.mu.Lock()
	defer h.mu.Unlock()
	for {
		k := 0
		for _, l := range h.said {
			if strings.HasPrefix(l, prefix) {
				k++
			}
		}
		if k >= n {
			return
		}
		if h.eof || late {
			t.Fatalf("the helper said %d lines %q..., want %d: %q", k, prefix, n, h.said[max(0, len(h.said)-5):])
		}
		h.more.Wait()
	}
}

// wait waits for the helper to end, and gives its exit code and what it
// said.
func (h *helper) wait() (int, []string) {
	<-h.read
	h.cmd.Wait()
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cmd.ProcessState.ExitCode(), h.said
}

// kill kills the helper, as kill -9 does, and waits for it to end.
func (h *helper) kill() []string {
	h.cmd.Process.Kill()
	_, said := h.wait()
	return said
}

// A message whose handler makes the process exit each time is taken
// MaxAttempts times, each take counted, and then it is dead, and no
// handler gets it again. MaxAttempts is 5 here, the 20 of the docs with
// QUEUE_STRESS.
func TestCrashingHandler(t *testing.T) {
	t.Parallel()
	attempts := sized(5, 0)
	want := attempts
	if want == 0 {
		want = defaultMaxAttempts
	}
	path := filepath.Join(t.TempDir(), "q.db")
	db := openPath(t, path)
	q := newQueue(t, db, "jobs")
	publish(t, q, "boom")
	for run := 1; run <= want+1; run++ {
		h := startHelper(t, "crash", path, fmt.Sprint("QUEUE_TEST_ATTEMPTS=", attempts))
		code, said := h.wait()
		if run <= want && (code != 3 || len(said) != 1 || said[0] != fmt.Sprint("taken ", run)) {
			t.Fatalf("run %d: exit code %d, said %q, want taken %d and the exit", run, code, said, run)
		}
		if run > want && (code != 0 || len(said) != 1 || said[0] != "idle") {
			t.Fatalf("run %d: exit code %d, said %q, want no message", run, code, said)
		}
	}
	r := rowsOf(t, db, defaultTable, "1")
	if len(r) != 1 || r[0].state != stateDead || r[0].attempt != want || r[0].err.String != leaseEnded {
		t.Fatalf("the message: %+v, want it dead after %d attempts, with why", r, want)
	}
}

// When the process that holds a message is killed, a Consume that waits
// takes it once its hold ends, within a second, and not at the next poll.
func TestKilledHolder(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "q.db")
	db := openPath(t, path)
	q := newQueue(t, db, "jobs")
	publish(t, q, "x")
	h := startHelper(t, "hold", path)
	h.waitFor(t, "taken", 1)
	got := make(chan time.Time, 1)
	consume(t, q, func(context.Context, *Message) error {
		got <- time.Now()
		return nil
	}, timed(func(t *timing) { t.poll = time.Hour }))
	time.Sleep(100 * time.Millisecond)
	h.kill()
	r := rowsOf(t, db, defaultTable, "1")
	if len(r) != 1 || r[0].state != stateTaken || r[0].attempt != 1 {
		t.Fatalf("after the kill: %+v, want the message held", r)
	}
	holdEnds := time.UnixMilli(r[0].runAt)
	at := recv(t, got, "the message is taken again")
	t.Logf("taken %v after the hold ended", at.Sub(holdEnds))
	if at.Before(holdEnds.Add(-5*time.Millisecond)) || at.After(holdEnds.Add(time.Second)) {
		t.Fatalf("taken %v after the hold ended, want within a second", at.Sub(holdEnds))
	}
}

// presentBodies gives the bodies of the messages in the table.
func presentBodies(t *testing.T, db *sql.DB) map[string]bool {
	t.Helper()
	rows, err := db.Query(`SELECT body FROM ` + defaultTable)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			t.Fatal(err)
		}
		out[string(b)] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// integrity fails the test unless db passes integrity_check.
func integrity(t *testing.T, db *sql.DB) {
	t.Helper()
	var ok string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
		t.Fatalf("integrity_check: %q, %v", ok, err)
	}
}

// A process killed while it publishes and consumes loses no message whose
// Publish returned: each is in the table, or a handler got it. A message
// published in a transaction comes with the row of the program the
// transaction wrote. 4 kills, 20 with QUEUE_STRESS.
func TestKillKeepsPublished(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("kills processes")
	}
	path := filepath.Join(t.TempDir(), "q.db")
	db := openPath(t, path)
	newQueue(t, db, "jobs")
	if _, err := db.Exec(`CREATE TABLE orders (body TEXT PRIMARY KEY) STRICT`); err != nil {
		t.Fatal(err)
	}
	published, handled := map[string]bool{}, map[string]bool{}
	for round := range sized(4, 20) {
		h := startHelper(t, "publish", path)
		h.waitFor(t, "published ", 200)
		time.Sleep(time.Duration(rand.IntN(50)) * time.Millisecond)
		for _, l := range h.kill() {
			switch f := strings.Fields(l); f[0] {
			case "published":
				published[f[1]] = len(f) == 3
			case "handled":
				handled[f[1]] = true
			case "ready":
			default:
				t.Fatalf("round %d: the helper said %q", round, l)
			}
		}
		integrity(t, db)
		there := presentBodies(t, db)
		orders := map[string]bool{}
		for _, b := range column(t, db, `SELECT body FROM orders`) {
			orders[b] = true
		}
		lost := 0
		for b, inTx := range published {
			if !there[b] && !handled[b] {
				lost++
				t.Errorf("round %d: %s was published and is gone, never handled", round, b)
			}
			if inTx && !orders[b] {
				t.Errorf("round %d: %s was published in a transaction whose row is gone", round, b)
			}
			if lost > 10 {
				t.FailNow()
			}
		}
		t.Logf("round %d: %d published, %d handled, %d in the table", round, len(published), len(handled), len(there))
	}
}

// column gives the first column of the rows of a query, as text.
func column(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// Processes that publish, consume and write rows of their own at once, on
// one database, get no error: no "database is locked", no SQLITE_BUSY.
// And each message published is handled or waits in the table. 3 processes
// for 1.5 seconds, 30 with QUEUE_STRESS.
func TestProcessesNoLocked(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("runs processes")
	}
	run := time.Duration(sized(1500, 30_000)) * time.Millisecond
	path := filepath.Join(t.TempDir(), "q.db")
	db := openPath(t, path)
	newQueue(t, db, "jobs") // the tables, before the processes start
	for _, s := range []string{
		`CREATE TABLE orders (body TEXT PRIMARY KEY) STRICT`,
		`CREATE TABLE counts (name TEXT PRIMARY KEY, n INTEGER NOT NULL) STRICT`,
		`INSERT INTO counts VALUES ('handled', 0), ('written', 0)`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	var hs []*helper
	for range 3 {
		hs = append(hs, startHelper(t, "busy", path, fmt.Sprint("QUEUE_TEST_RUN=", run.Milliseconds())))
	}
	published, handled := map[string]bool{}, map[string]bool{}
	for i, h := range hs {
		code, said := h.wait()
		for _, l := range said {
			switch f := strings.Fields(l); f[0] {
			case "published":
				published[f[1]] = true
			case "handled":
				handled[f[1]] = true
			case "done":
			default:
				t.Errorf("process %d said %q", i, l)
			}
		}
		if code != 0 {
			t.Errorf("process %d: exit code %d", i, code)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	// The processes publish faster than they handle, so what they left is
	// looked for in the table: draining it can take longer than the run.
	there := presentBodies(t, db)
	t.Logf("%d published, %d handled by the processes, %d left, %d rows written", len(published), len(handled),
		len(there), count(t, db, `SELECT n FROM counts WHERE name = 'written'`))
	if len(published) < 100 {
		t.Fatalf("%d published", len(published))
	}
	lost := 0
	for b := range published {
		if !handled[b] && !there[b] {
			lost++
		}
	}
	if lost > 0 {
		t.Errorf("%d messages published are neither handled nor in the table", lost)
	}
	integrity(t, db)
	orders := count(t, db, `SELECT count(*) FROM orders`)
	inTx := 0
	for b := range published {
		if strings.Contains(b, "-t") {
			inTx++
		}
	}
	if orders != inTx {
		t.Errorf("%d rows of orders, %d messages published with them", orders, inTx)
	}
}
