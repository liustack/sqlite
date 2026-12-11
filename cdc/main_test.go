// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package cdc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/liustack/sqlite"
	"github.com/liustack/sqlite/queue"
)

// The tests that write from another process run this test binary with
// helperEnv naming one of helpers, and dbEnv the database file.
const (
	helperEnv = "CDC_TEST_HELPER"
	dbEnv     = "CDC_TEST_DB"
)

func TestMain(m *testing.M) {
	if name := os.Getenv(helperEnv); name != "" {
		os.Exit(runHelper(name, os.Getenv(dbEnv)))
	}
	// A minute is long for a test.
	checkEvery = 100 * time.Millisecond
	os.Exit(m.Run())
}

// helpers are what another process does to the database.
var helpers = map[string]func(db *sql.DB) error{
	// insert writes rows 1000 to 1049 of orders, one statement each.
	"insert": func(db *sql.DB) error {
		for i := 1000; i < 1050; i++ {
			if _, err := db.Exec(`INSERT INTO orders (id, status) VALUES (?, 'new')`, i); err != nil {
				return err
			}
		}
		return nil
	},
}

func runHelper(name, path string) int {
	h := helpers[name]
	if h == nil {
		fmt.Printf("no helper %q\n", name)
		return 1
	}
	db, err := sqlite.Open("file:" + filepath.ToSlash(path))
	if err != nil {
		fmt.Println(err)
		return 1
	}
	defer db.Close()
	if err := h(db); err != nil {
		fmt.Println(err)
		return 1
	}
	return 0
}

// openDB opens a new database file, with a table orders.
func openDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "w.db")
	db := openPath(t, path)
	mustExec(t, db, `CREATE TABLE orders (id INTEGER PRIMARY KEY, status TEXT, total REAL, note TEXT, data BLOB)`)
	return db, path
}

func openPath(t *testing.T, path string, opts ...sqlite.Option) *sql.DB {
	t.Helper()
	db, err := sqlite.Open("file:"+filepath.ToSlash(path), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func mustExec(t *testing.T, db interface {
	Exec(string, ...any) (sql.Result, error)
}, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func count(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// watch watches table with opts, and gives its queue with the subscription
// "s", which start consumes: a change goes only to the subscriptions there
// as it is written.
func watch(t *testing.T, db *sql.DB, table string, opts ...Option) *queue.Queue {
	t.Helper()
	q, err := Watch(t.Context(), db, table, opts...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Subscribe(t.Context(), "s"); err != nil {
		t.Fatal(err)
	}
	return q
}

// A change is a change as a handler of start gets it, with what its
// message says of it.
type change struct {
	*Change
	ID      int64
	Attempt int
	Error   string
	At      time.Time
}

// A run is a Consume of the subscription "s" in a goroutine of its own,
// whose handler records each change it gets, and each Missed message
// (lost).
type run struct {
	cancel context.CancelFunc
	done   chan error
	mu     sync.Mutex
	got    []*change
	lost   []error
	errs   []error
}

// start consumes the subscription "s" of q with a handler that records each
// change and returns nil, unless h is given.
func start(t *testing.T, q *queue.Queue, h func(context.Context, *change) error, opts ...queue.ConsumeOption) *run {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &run{cancel: cancel, done: make(chan error, 1)}
	opts = append([]queue.ConsumeOption{queue.OnError(func(err error) {
		r.mu.Lock()
		r.errs = append(r.errs, err)
		r.mu.Unlock()
	})}, opts...)
	go func() {
		s, err := q.Subscribe(ctx, "s")
		if err != nil {
			r.done <- err
			return
		}
		r.done <- s.Consume(ctx, func(ctx context.Context, m *queue.Message) error {
			c, err := Decode(m)
			if errors.Is(err, ErrChangesLost) {
				r.mu.Lock()
				r.lost = append(r.lost, err)
				r.mu.Unlock()
				return nil
			}
			if err != nil {
				return queue.NoRetry(err)
			}
			ch := &change{Change: c, ID: m.ID, Attempt: m.Attempt, Error: m.Error, At: m.PublishedAt}
			if h != nil {
				if err := h(ctx, ch); err != nil {
					return err
				}
			}
			r.mu.Lock()
			r.got = append(r.got, ch)
			r.mu.Unlock()
			return nil
		}, opts...)
	}()
	t.Cleanup(func() { r.stop(t) })
	return r
}

// stop ends the Consume, once, and gives what it returned.
func (r *run) stop(t *testing.T) error {
	t.Helper()
	r.cancel()
	select {
	case err, ok := <-r.done:
		if !ok {
			return nil
		}
		close(r.done)
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("Consume did not return within 30 s of the end of its context")
	}
	return nil
}

// returned waits for the Consume to return by itself, and gives what it
// returned.
func (r *run) returned(t *testing.T) error {
	t.Helper()
	select {
	case err := <-r.done:
		close(r.done)
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("Consume did not return within 20 s")
	}
	return nil
}

// changes gives the changes the handler got.
func (r *run) changes() []*change {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.got)
}

// losts gives the errors of the Missed messages the handler got.
func (r *run) losts() []error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.lost)
}

// errors gives the errors OnError got.
func (r *run) errors() []error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.errs)
}

// wait waits until the handler got n changes, and gives them by ID.
func (r *run) wait(t *testing.T, n int) []*change {
	t.Helper()
	eventually(t, 20*time.Second, fmt.Sprintf("%d changes", n), func() bool { return len(r.changes()) >= n })
	got := r.changes()
	sort.Slice(got, func(i, j int) bool { return got[i].ID < got[j].ID })
	return got
}

// waitLost waits until the handler got n Missed messages, and gives the
// first error of Decode.
func (r *run) waitLost(t *testing.T, n int) error {
	t.Helper()
	eventually(t, 20*time.Second, fmt.Sprintf("%d Missed messages", n), func() bool { return len(r.losts()) >= n })
	return r.losts()[0]
}

// waitErr waits until OnError got an error that is target.
func (r *run) waitErr(t *testing.T, target error) error {
	t.Helper()
	var found error
	eventually(t, 20*time.Second, fmt.Sprintf("an error of OnError that is %v", target), func() bool {
		for _, err := range r.errors() {
			if errors.Is(err, target) {
				found = err
				return true
			}
		}
		return false
	})
	return found
}

func eventually(t *testing.T, d time.Duration, what string, f func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for !f() {
		if time.Now().After(end) {
			t.Fatalf("not within %v: %s", d, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// values decodes a row of a change.
func values(t *testing.T, row json.RawMessage) map[string]any {
	t.Helper()
	v, err := Values(row)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// ids gives the id of New, or else Old, of each change.
func ids(t *testing.T, cs []*change) []int64 {
	t.Helper()
	var out []int64
	for _, c := range cs {
		row := c.New
		if row == nil {
			row = c.Old
		}
		out = append(out, values(t, row)["id"].(int64))
	}
	return out
}

// pending is how many changes of table wait for the subscriptions of its
// queue, or are dead.
func pending(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	return count(t, db, `SELECT count(*) FROM _liustack_queue_deliveries WHERE queue = ?`, queueName(lower(table)))
}

// kept is how many messages of table its queue keeps: changes and Missed,
// handled or not.
func kept(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	return count(t, db, `SELECT count(*) FROM _liustack_queue WHERE queue = ?`, queueName(lower(table)))
}

func itoa(i int) string { return strconv.Itoa(i) }

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

// fileStats is what sqlite.Stats tells of the file at path.
func fileStats(t *testing.T, path string) sqlite.FileStats {
	t.Helper()
	want, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range sqlite.Stats().Files {
		if got, err := filepath.EvalSymlinks(f.Path); err == nil && got == want {
			return f
		}
	}
	t.Fatalf("sqlite.Stats has no file %s", path)
	return sqlite.FileStats{}
}
