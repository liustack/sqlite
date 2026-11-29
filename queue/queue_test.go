// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/liustack/sqlite"
)

const hour = time.Hour

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	return openPath(t, filepath.Join(t.TempDir(), "q.db"))
}

func openPath(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=journal_mode(wal)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// newQueue is a queue that never finds a message by polling: a Pop that
// returns was woken by the write, or by the time a message came due.
func newQueue(t *testing.T, db *sql.DB, name string, opts ...Option) *Queue {
	t.Helper()
	q, err := New(t.Context(), db, name, opts...)
	if err != nil {
		t.Fatal(err)
	}
	q.poll = hour
	return q
}

func push(t *testing.T, q *Queue, tx Execer, body string, opts ...PushOption) {
	t.Helper()
	if err := q.Push(t.Context(), tx, []byte(body), opts...); err != nil {
		t.Fatal(err)
	}
}

// pop is the next message, which must be there within a second.
func pop(t *testing.T, q *Queue) *Message {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	m, err := q.Pop(ctx)
	if err != nil {
		t.Fatalf("Pop: %v", err)
	}
	return m
}

// noPop checks that no message can be taken within d.
func noPop(t *testing.T, q *Queue, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	if m, err := q.Pop(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Pop gave %+v, %v: want no message", m, err)
	}
}

// row is a message as the table has it.
type row struct {
	state, attempt int
	token          int64
	err            sql.NullString
	body           []byte
}

func rowOf(t *testing.T, db *sql.DB, table string, id int64) (r row, ok bool) {
	t.Helper()
	err := db.QueryRow(`SELECT state, attempt, token, error, body FROM `+table+` WHERE id = ?`, id).
		Scan(&r.state, &r.attempt, &r.token, &r.err, &r.body)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return r, true
}

func count(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPushPopAck(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "emails")
	push(t, q, db, "a")
	push(t, q, db, "b")
	if err := q.Push(t.Context(), db, nil); err != nil {
		t.Fatalf("Push of a nil body: %v", err)
	}
	for i, want := range []string{"a", "b", ""} {
		m := pop(t, q)
		if string(m.Body) != want || m.Attempt != 1 || m.ID != int64(i+1) {
			t.Fatalf("message %d: %+v, want body %q, attempt 1", i, m, want)
		}
		if d := time.Until(m.Deadline); d < 4*time.Minute || d > 5*time.Minute+time.Millisecond {
			t.Fatalf("deadline in %v, want the default 5 minutes, rounded up to the millisecond", d)
		}
		if err := m.Ack(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, ok := rowOf(t, db, DefaultTable, m.ID); ok {
			t.Fatal("the row of a message with no key is still there after Ack")
		}
	}
	noPop(t, q, 50*time.Millisecond)
	// An id is not used again once the table is empty.
	push(t, q, db, "c")
	if m := pop(t, q); m.ID != 4 {
		t.Fatalf("id %d after three messages that are gone, want 4", m.ID)
	}
}

func TestNew(t *testing.T) {
	db := openDB(t)
	ctx := t.Context()
	for _, c := range []struct {
		name string
		opts []Option
	}{
		{"", nil},
		{"q", []Option{Table("")}},
		{"q", []Option{Table("my queue")}},
		{"q", []Option{Table(`x"; DROP TABLE y; --`)}},
		{"q", []Option{Table("1abc")}},
		{"q", []Option{Timeout(0)}},
		{"q", []Option{Timeout(-time.Second)}},
		{"q", []Option{MaxAttempts(0)}},
	} {
		if _, err := New(ctx, db, c.name, c.opts...); err == nil {
			t.Errorf("New(%q) with bad options: no error", c.name)
		}
	}
	// A table of that name that is something else.
	if _, err := db.Exec(`CREATE TABLE other (id INTEGER PRIMARY KEY, body BLOB)`); err != nil {
		t.Fatal(err)
	}
	if _, err := New(ctx, db, "q", Table("other")); err == nil {
		t.Error("New on a table that is not a queue: no error")
	}
	// A database with no file.
	mem, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	if _, err := New(ctx, mem, "q"); err == nil {
		t.Error("New on a memory database: no error")
	}
	// Two queues of one table, and a queue of a table of its own, do not
	// see each other's messages. New twice is fine.
	a, b := newQueue(t, db, "a"), newQueue(t, db, "b")
	c := newQueue(t, db, "a", Table("mine"))
	newQueue(t, db, "a")
	push(t, a, db, "for a")
	push(t, c, db, "for mine")
	noPop(t, b, 50*time.Millisecond)
	if m := pop(t, c); string(m.Body) != "for mine" {
		t.Fatalf("queue of table mine got %q", m.Body)
	}
	if m := pop(t, a); string(m.Body) != "for a" {
		t.Fatalf("queue a got %q", m.Body)
	}
	if n := count(t, db, `SELECT count(*) FROM mine`); n != 1 {
		t.Fatalf("table mine has %d rows, want 1", n)
	}
}

// A message pushed in a transaction is there once the transaction commits,
// and a Pop that waits takes it then, without polling. One that is rolled
// back is never there.
func TestPushTx(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	push(t, q, tx, "rolled back")
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	noPop(t, q, 50*time.Millisecond)

	got := make(chan *Message, 1)
	go func() {
		m, err := q.Pop(context.Background())
		if err != nil {
			t.Error(err)
		}
		got <- m
	}()
	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	push(t, q, tx, "committed")
	select {
	case m := <-got:
		t.Fatalf("Pop gave %+v before the commit", m)
	case <-time.After(50 * time.Millisecond):
	}
	start := time.Now()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-got:
		if string(m.Body) != "committed" {
			t.Fatalf("got %q", m.Body)
		}
		t.Logf("a waiting Pop had the message %v after Commit returned", time.Since(start))
	case <-time.After(time.Second):
		t.Fatal("a waiting Pop did not get the message of a committed transaction")
	}
}

func TestDelay(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	push(t, q, db, "now")
	start := time.Now()
	push(t, q, db, "later", Delay(150*time.Millisecond))
	if m := pop(t, q); string(m.Body) != "now" {
		t.Fatalf("got %q first", m.Body)
	}
	m := pop(t, q) // woken by the time the message comes due
	if d := time.Since(start); string(m.Body) != "later" || d < 150*time.Millisecond {
		t.Fatalf("got %q after %v, want later after 150ms", m.Body, d)
	}
	// Times are kept in milliseconds: one that is waited for is rounded up,
	// so a message never comes early, whenever in the millisecond it was
	// pushed or given back.
	for range 50 {
		start := time.Now()
		push(t, q, db, "soon", Delay(3*time.Millisecond))
		m := pop(t, q)
		if d := time.Since(start); d < 3*time.Millisecond {
			t.Fatalf("a message delayed 3ms came after %v", d)
		}
		start = time.Now()
		if err := m.Retry(t.Context(), 3*time.Millisecond, nil); err != nil {
			t.Fatal(err)
		}
		m = pop(t, q)
		if d := time.Since(start); d < 3*time.Millisecond {
			t.Fatalf("a message given back for 3ms came after %v", d)
		}
		if err := m.Ack(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

// A key lets one message of the queue in for as long as its row is there:
// while it waits, is taken, is done and kept, or is dead.
func TestKey(t *testing.T) {
	db := openDB(t)
	q, other := newQueue(t, db, "jobs"), newQueue(t, db, "other")
	push(t, q, db, "first", Key("k"))
	push(t, q, db, "second", Key("k"))
	push(t, other, db, "other queue", Key("k"))
	push(t, q, db, "no key", Key(""))
	push(t, q, db, "no key")
	if n := count(t, db, `SELECT count(*) FROM `+DefaultTable+` WHERE queue = 'jobs'`); n != 3 {
		t.Fatalf("%d rows, want 3: one for the key and two with no key", n)
	}
	m := pop(t, q)
	if string(m.Body) != "first" {
		t.Fatalf("got %q", m.Body)
	}
	push(t, q, db, "while taken", Key("k"))
	q.keep = 0 // the Acks from here on keep a done row for no time
	if err := m.Ack(t.Context()); err != nil {
		t.Fatal(err)
	}
	r, ok := rowOf(t, db, DefaultTable, m.ID)
	if !ok || r.state != stateDone || len(r.body) != 0 {
		t.Fatalf("row of a message with a key after Ack: %+v, %v: want it kept as done with no body", r, ok)
	}
	push(t, q, db, "after done", Key("k"))
	if n := count(t, db, `SELECT count(*) FROM `+DefaultTable+` WHERE queue = 'jobs' AND dedup_key = 'k'`); n != 1 {
		t.Fatalf("%d rows with the key, want 1", n)
	}
	// A done row goes once it was kept long enough, and the key is free.
	push(t, q, db, "dead", Key("d"))
	for range 2 {
		pop(t, q).Ack(t.Context())
	}
	md := pop(t, q)
	if err := md.Fail(t.Context(), errors.New("no")); err != nil {
		t.Fatal(err)
	}
	q.purged = time.Time{}
	noPop(t, q, 50*time.Millisecond) // a Pop cleans up
	if _, ok := rowOf(t, db, DefaultTable, m.ID); ok {
		t.Fatal("a done row past its time was not deleted")
	}
	push(t, q, db, "again", Key("k"))
	if m := pop(t, q); string(m.Body) != "again" {
		t.Fatalf("got %q", m.Body)
	}
	// A dead message keeps its key, and is never deleted.
	push(t, q, db, "dead again", Key("d"))
	noPop(t, q, 50*time.Millisecond)
	if r, ok := rowOf(t, db, DefaultTable, md.ID); !ok || r.state != stateDead {
		t.Fatalf("the dead row: %+v, %v", r, ok)
	}
}

// What each way out of a message does to its count of attempts and to where
// it goes next.
func TestAttempts(t *testing.T) {
	db := openDB(t)
	ctx := t.Context()
	q := newQueue(t, db, "jobs", MaxAttempts(3), Timeout(80*time.Millisecond))
	cause := errors.New("smtp down")

	t.Run("retry", func(t *testing.T) {
		push(t, q, db, "r")
		m := pop(t, q)
		start := time.Now()
		if err := m.Retry(ctx, 100*time.Millisecond, cause); err != nil {
			t.Fatal(err)
		}
		if r, _ := rowOf(t, db, DefaultTable, m.ID); r.state != stateReady || r.attempt != 1 || r.err.String != "smtp down" {
			t.Fatalf("after Retry: %+v", r)
		}
		m = pop(t, q)
		if d := time.Since(start); m.Attempt != 2 || d < 100*time.Millisecond {
			t.Fatalf("attempt %d after %v, want 2 after the delay", m.Attempt, d)
		}
		if err := m.Retry(ctx, 0, nil); err != nil {
			t.Fatal(err)
		}
		m = pop(t, q)
		if m.Attempt != 3 {
			t.Fatalf("attempt %d, want 3", m.Attempt)
		}
		// The last attempt: Retry makes it dead.
		if err := m.Retry(ctx, 0, cause); err != nil {
			t.Fatal(err)
		}
		if r, _ := rowOf(t, db, DefaultTable, m.ID); r.state != stateDead || r.attempt != 3 || r.err.String != "smtp down" {
			t.Fatalf("after the last Retry: %+v, want dead", r)
		}
		noPop(t, q, 30*time.Millisecond)
	})
	t.Run("fail", func(t *testing.T) {
		push(t, q, db, "f")
		m := pop(t, q)
		if err := m.Fail(ctx, cause); err != nil {
			t.Fatal(err)
		}
		if r, _ := rowOf(t, db, DefaultTable, m.ID); r.state != stateDead || r.attempt != 1 || r.err.String != "smtp down" {
			t.Fatalf("after Fail: %+v", r)
		}
		noPop(t, q, 30*time.Millisecond)
	})
	t.Run("release", func(t *testing.T) {
		push(t, q, db, "rel")
		for range 5 { // more often than MaxAttempts: none counts
			m := pop(t, q)
			if m.Attempt != 1 {
				t.Fatalf("attempt %d after a Release, want 1", m.Attempt)
			}
			if err := m.Release(ctx); err != nil {
				t.Fatal(err)
			}
		}
		// Also the last attempt can be given back.
		m := pop(t, q)
		m.Retry(ctx, 0, nil)
		m = pop(t, q)
		m.Retry(ctx, 0, nil)
		m = pop(t, q)
		if m.Attempt != 3 {
			t.Fatalf("attempt %d, want 3", m.Attempt)
		}
		if err := m.Release(ctx); err != nil {
			t.Fatal(err)
		}
		if m = pop(t, q); m.Attempt != 3 {
			t.Fatalf("attempt %d after the last attempt was released, want 3 again", m.Attempt)
		}
		m.Ack(ctx)
	})
	t.Run("timeout", func(t *testing.T) {
		push(t, q, db, "t")
		var id int64
		for want := 1; want <= 3; want++ {
			m := pop(t, q) // the second and third wait for the time limit of the one before
			if m.Attempt != want {
				t.Fatalf("attempt %d, want %d", m.Attempt, want)
			}
			id = m.ID
		}
		// The third ran out of time too: the next Pop makes it dead.
		noPop(t, q, 200*time.Millisecond)
		if r, _ := rowOf(t, db, DefaultTable, id); r.state != stateDead || r.attempt != 3 || !r.err.Valid {
			t.Fatalf("after three attempts that ran out of time: %+v, want dead", r)
		}
	})
}

// Once another Pop took the message, nothing of the one before changes it.
// Until then, it can still be confirmed past its time limit.
func TestExpired(t *testing.T) {
	db := openDB(t)
	ctx := t.Context()
	q := newQueue(t, db, "jobs", Timeout(50*time.Millisecond))
	push(t, q, db, "x")
	old := pop(t, q)
	time.Sleep(60 * time.Millisecond)
	cur := pop(t, q)
	if cur.ID != old.ID || cur.Attempt != 2 {
		t.Fatalf("second Pop: %+v", cur)
	}
	before, _ := rowOf(t, db, DefaultTable, old.ID)
	for name, f := range map[string]func() error{
		"Ack":     func() error { return old.Ack(ctx) },
		"Retry":   func() error { return old.Retry(ctx, 0, nil) },
		"Fail":    func() error { return old.Fail(ctx, nil) },
		"Release": func() error { return old.Release(ctx) },
	} {
		if err := f(); !errors.Is(err, ErrExpired) {
			t.Errorf("%s of a message taken again: %v, want ErrExpired", name, err)
		}
	}
	if after, ok := rowOf(t, db, DefaultTable, old.ID); !ok || after.state != before.state || after.attempt != before.attempt || after.token != before.token {
		t.Fatalf("the row changed: %+v, was %+v", after, before)
	}
	// Past the limit and not taken again: the confirmation counts.
	time.Sleep(60 * time.Millisecond)
	if err := cur.Ack(ctx); err != nil {
		t.Fatalf("Ack past the time limit, not taken again: %v", err)
	}
	if err := cur.Ack(ctx); !errors.Is(err, ErrExpired) {
		t.Fatalf("second Ack: %v, want ErrExpired", err)
	}
}

// A Pop that waits is woken by a push of the process however the
// connections of the pool came and went, and never sleeps through one.
func TestWake(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	db.SetMaxIdleConns(0)
	push(t, q, db, "warm")
	pop(t, q).Ack(t.Context())
	for i := range 300 {
		got := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			m, err := q.Pop(ctx)
			if err == nil {
				err = m.Ack(ctx)
			}
			got <- err
		}()
		// From a Pop that has not looked yet to one fast asleep.
		time.Sleep(time.Duration(i%30) * 100 * time.Microsecond)
		t0 := time.Now()
		push(t, q, db, "x")
		pushed := time.Since(t0)
		var err error
		select {
		case err = <-got:
		case <-time.After(1500 * time.Millisecond):
			// Late: say whether the Pop sleeps with a message there, or
			// the machine stands still.
			buf := make([]byte, 1<<20)
			buf = buf[:runtime.Stack(buf, true)]
			var ready, taken int
			db.QueryRow("SELECT count(*) FILTER (WHERE state = 0), count(*) FILTER (WHERE state = 1) FROM "+DefaultTable).Scan(&ready, &taken)
			q.mu.Lock()
			t.Logf("round %d: no message after 1.5 s. Push took %v, %d rows ready, %d taken, empty=%v at count %d, %d in q.ready, %d being taken, passed=%v\n%s", i, pushed, ready, taken, q.empty, q.emptyGen, len(q.ready), len(q.claiming), q.passed, buf)
			q.mu.Unlock()
			err = <-got
		}
		if err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
	}
}

// A message that another process pushed is found by polling.
func TestOtherProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	db := openPath(t, path)
	q := newQueue(t, db, "jobs")
	q.poll = 50 * time.Millisecond
	done := make(chan error, 1)
	go func() { done <- helper(pushEnv, path).Run() }()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	m, err := q.Pop(ctx)
	if err != nil {
		t.Fatalf("Pop: %v (the other process: %v)", err, <-done)
	}
	if string(m.Body) != "from another process" {
		t.Fatalf("got %q", m.Body)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A Pop whose context ends leaves no message taken that no one holds.
func TestPopCancel(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := q.Pop(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Pop with a context that ended: %v", err)
	}
	const n = 400
	var held atomic.Int64
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := 0; j < n/8; j++ {
				push(t, q, db, "x")
			}
		})
		wg.Go(func() {
			for j := 0; j < n; j++ {
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration((i+j)%7)*50*time.Microsecond)
				m, err := q.Pop(ctx)
				cancel()
				if err == nil {
					held.Add(1)
					_ = m
				} else if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("Pop: %v", err)
				}
			}
		})
	}
	wg.Wait()
	taken := count(t, db, `SELECT count(*) FROM `+DefaultTable+` WHERE state = ?`, stateTaken)
	if int64(taken) != held.Load() {
		t.Fatalf("%d rows are taken, and %d messages were handed out", taken, held.Load())
	}
	if bad := count(t, db, `SELECT count(*) FROM `+DefaultTable+` WHERE state = ? AND attempt <> 0`, stateReady); bad != 0 {
		t.Fatalf("%d waiting rows count an attempt no one got", bad)
	}
	if total := count(t, db, `SELECT count(*) FROM `+DefaultTable); total != n {
		t.Fatalf("%d rows, want %d", total, n)
	}
}

// Many goroutines push and pop: every message is handed out once, and no
// call fails.
func TestConcurrent(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	const pushers, poppers, each = 32, 16, 100
	seen := make([]atomic.Int32, pushers*each)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var left atomic.Int64
	left.Store(pushers * each)
	var wg sync.WaitGroup
	for p := range pushers {
		wg.Go(func() {
			for i := range each {
				if err := q.Push(ctx, db, []byte(strconv.Itoa(p*each+i))); err != nil {
					if ctx.Err() == nil {
						t.Errorf("Push: %v", err)
					}
					cancel() // the Pops would wait for this message for ever
					return
				}
			}
		})
	}
	for range poppers {
		wg.Go(func() {
			for {
				m, err := q.Pop(ctx)
				if err != nil {
					if ctx.Err() == nil {
						t.Errorf("Pop: %v", err)
					}
					return
				}
				n, _ := strconv.Atoi(string(m.Body))
				seen[n].Add(1)
				if err := m.Ack(context.Background()); err != nil {
					t.Errorf("Ack: %v", err)
				}
				if left.Add(-1) == 0 {
					cancel()
				}
			}
		})
	}
	wg.Wait()
	for i := range seen {
		if n := seen[i].Load(); n != 1 {
			t.Fatalf("message %d was handed out %d times", i, n)
		}
	}
	if n := count(t, db, `SELECT count(*) FROM `+DefaultTable); n != 0 {
		t.Fatalf("%d rows left", n)
	}
}

// Processes that take messages are killed at random while two of them run:
// every message is handled at least once, and none is left or lost.
func TestKilledProcesses(t *testing.T) {
	if testing.Short() {
		t.Skip("kills processes for some seconds")
	}
	path := filepath.Join(t.TempDir(), "q.db")
	db := openPath(t, path)
	q := newQueue(t, db, "jobs")
	if _, err := db.Exec(`CREATE TABLE seen (body TEXT)`); err != nil {
		t.Fatal(err)
	}
	const n = 4000
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		push(t, q, tx, strconv.Itoa(i))
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	procs := []*os.Process{nil, nil}
	start := func(i int) {
		cmd := helper(consumeEnv, path)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		procs[i] = cmd.Process
		go cmd.Wait()
	}
	start(0)
	start(1)
	defer func() {
		for _, p := range procs {
			p.Kill()
		}
	}()
	deadline := time.Now().Add(2 * time.Minute)
	for i := 0; ; i++ {
		time.Sleep(time.Duration(100+i%5*40) * time.Millisecond)
		if count(t, db, `SELECT count(*) FROM `+DefaultTable+` WHERE state IN (?, ?)`, stateReady, stateTaken) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d messages still wait after 2 minutes", count(t, db, `SELECT count(*) FROM `+DefaultTable))
		}
		procs[i%2].Kill()
		start(i % 2)
	}
	if dead := count(t, db, `SELECT count(*) FROM `+DefaultTable); dead != 0 {
		t.Fatalf("%d rows left, dead or done: want every message confirmed and gone", dead)
	}
	if got := count(t, db, `SELECT count(DISTINCT body) FROM seen`); got != n {
		t.Fatalf("%d messages were handled, want %d", got, n)
	}
	t.Logf("%d messages handled %d times", n, count(t, db, `SELECT count(*) FROM seen`))
}

func ExampleQueue() {
	dir, _ := os.MkdirTemp("", "queue")
	defer os.RemoveAll(dir)
	db, _ := sql.Open("sqlite", filepath.Join(dir, "app.db"))
	defer db.Close()
	ctx := context.Background()

	q, err := New(ctx, db, "emails")
	if err != nil {
		panic(err)
	}
	if err := q.Push(ctx, db, []byte("welcome, ada")); err != nil {
		panic(err)
	}
	m, err := q.Pop(ctx)
	if err != nil {
		panic(err)
	}
	fmt.Printf("%s (attempt %d)\n", m.Body, m.Attempt)
	if err := m.Ack(ctx); err != nil {
		panic(err)
	}
	// Output: welcome, ada (attempt 1)
}

// The table is the caller's to read and to mend: a dead message set back to
// ready with SQL, as docs/queue.md says, is handed out again from its first
// attempt.
func TestDeadAgain(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	push(t, q, db, "x")
	m := pop(t, q)
	if err := m.Fail(t.Context(), errors.New("no")); err != nil {
		t.Fatal(err)
	}
	var id int64
	var cause string
	if err := db.QueryRow(`SELECT id, error FROM `+DefaultTable+` WHERE state = 3`).Scan(&id, &cause); err != nil || id != m.ID || cause != "no" {
		t.Fatalf("the dead message: id %d, error %q, %v", id, cause, err)
	}
	if _, err := db.Exec(`UPDATE `+DefaultTable+` SET state = 0, attempt = 0, run_at = 0, error = NULL, ended_at = NULL WHERE id = ? AND state = 3`, id); err != nil {
		t.Fatal(err)
	}
	again := pop(t, q)
	if again.ID != m.ID || again.Attempt != 1 || string(again.Body) != "x" {
		t.Fatalf("got message %d, attempt %d, %q", again.ID, again.Attempt, again.Body)
	}
	if err := m.Ack(t.Context()); !errors.Is(err, ErrExpired) {
		t.Fatalf("the first holder's Ack: %v, want ErrExpired", err)
	}
	if err := again.Ack(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// A Pop that finds every message that is ready in the hands of other Pops
// still wakes when the next one comes due: it does not sleep until the next
// poll.
func TestDueWhileTaking(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	push(t, q, db, "being taken")
	push(t, q, db, "later", Delay(100*time.Millisecond))
	var id int64
	if err := db.QueryRow(`SELECT min(id) FROM ` + DefaultTable).Scan(&id); err != nil {
		t.Fatal(err)
	}
	// As when another Pop of this Queue is taking the first message.
	q.mu.Lock()
	q.claiming[id] = struct{}{}
	q.mu.Unlock()
	if m := pop(t, q); string(m.Body) != "later" {
		t.Fatalf("got %q", m.Body)
	}
}

// sleeping starts a Pop that finds the only message of the queue in the
// hands of another Pop of this Queue, and returns once it has looked and
// gone to sleep. The message and what the Pop gets are returned.
func sleeping(t *testing.T, q *Queue, db *sql.DB) (id int64, got chan *Message) {
	t.Helper()
	push(t, q, db, "x")
	if err := db.QueryRow(`SELECT id FROM ` + DefaultTable).Scan(&id); err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.claiming[id] = struct{}{}
	q.mu.Unlock()
	got = make(chan *Message, 1)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	t.Cleanup(cancel)
	go func() {
		m, _ := q.Pop(ctx)
		got <- m
	}()
	for {
		q.mu.Lock()
		looked := q.empty
		q.mu.Unlock()
		if looked {
			return id, got
		}
		if ctx.Err() != nil {
			t.Fatal("the Pop did not look in a second")
		}
		time.Sleep(time.Millisecond)
	}
}

// A Pop that does not get the message it went for (a Retry or another
// process changed it first) looks again, though another Pop looked meanwhile
// and left the message to it.
func TestTakeFails(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	id, got := sleeping(t, q, db)
	// The Pop that is taking the message found it as it no longer is.
	q.mu.Lock()
	q.ready = []candidate{{id: id, token: 7}}
	q.mu.Unlock()
	// It tells, and one of the two gets the message: which is not said.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	m, _ := q.Pop(ctx)
	cancel()
	other := <-got
	switch {
	case m == nil && other == nil:
		t.Fatal("neither Pop got the message")
	case m != nil && other != nil:
		t.Fatalf("both Pops got a message: %d and %d", m.ID, other.ID)
	case m == nil:
		m = other
	}
	if m.ID != id || m.Attempt != 1 {
		t.Fatalf("got message %d on attempt %d, want %d on its first", m.ID, m.Attempt, id)
	}
}

// A Pop that left a message to the Pop taking it is told when that one has
// it, and wakes when the time limit of the message is over, with no write
// and no poll to wake it.
func TestTakenWhileLooking(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs", Timeout(50*time.Millisecond))
	id, got := sleeping(t, q, db)
	// The other Pop has the message now, and its handler never answers.
	if _, err := db.Exec(`UPDATE `+DefaultTable+` SET state = 1, attempt = 1, token = 1, run_at = ? WHERE id = ?`, time.Now().Add(30*time.Millisecond).UnixMilli(), id); err != nil {
		t.Fatal(err)
	}
	q.taken(id, true)
	if m := <-got; m == nil || m.ID != id || m.Attempt != 2 {
		t.Fatalf("got %+v, want message %d on its second attempt", m, id)
	}
}
