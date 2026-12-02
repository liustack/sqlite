// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/liustack/sqlite"
	"github.com/liustack/sqlite/internal/vfs"
)

// timed sets the waits of Consume for a test.
func timed(f func(*timing)) ConsumeOption {
	return consumeFunc(func(c *consumeConfig) { f(&c.t) })
}

// running is a Consume that runs in a goroutine of a test.
type running struct {
	cancel context.CancelFunc
	ended  chan struct{}
	err    error
}

// consume runs q.Consume until the test stops it, or ends.
func consume(t *testing.T, q *Queue, h func(context.Context, *Message) error, opts ...ConsumeOption) *running {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{cancel: cancel, ended: make(chan struct{})}
	go func() {
		r.err = q.Consume(ctx, h, opts...)
		close(r.ended)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.ended:
		case <-time.After(30 * time.Second):
			t.Error("Consume did not return 30s after its context ended")
		}
	})
	return r
}

// wait gives what Consume returned, failing the test if it does not return
// within d.
func (r *running) wait(t *testing.T, d time.Duration) error {
	t.Helper()
	select {
	case <-r.ended:
		return r.err
	case <-time.After(d):
		t.Fatalf("Consume did not return within %v", d)
		return nil
	}
}

// stop ends the context of the Consume and gives what it returned.
func (r *running) stop(t *testing.T, d time.Duration) error {
	t.Helper()
	r.cancel()
	return r.wait(t, d)
}

// A blocker is the SQL function block() of a database opened by
// blockingDB: a statement that calls it waits there until release is
// closed, holding the write lock.
type blocker struct {
	in      chan struct{} // has a value once block() is called
	release chan struct{}
}

// blockingDB opens a database whose connections have block(), with the
// parameters params in its name.
func blockingDB(t *testing.T, params ...string) (*sql.DB, *blocker) {
	t.Helper()
	b := &blocker{in: make(chan struct{}, 1), release: make(chan struct{})}
	dsn := "file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "q.db"))
	if len(params) > 0 {
		dsn += "?" + strings.Join(params, "&")
	}
	db, err := sqlite.Open(dsn,
		sqlite.WithFunction("block", 0, func([]driver.Value) (driver.Value, error) {
			select {
			case b.in <- struct{}{}:
			default:
			}
			<-b.release
			return nil, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		waitRounds()
		db.Close()
	})
	t.Cleanup(func() {
		select {
		case <-b.release:
		default:
			close(b.release) // a test that failed before it did
		}
	})
	return db, b
}

// inBatchAfter has a write of the program and then the next writes of the
// queue run in one batch of group commit: a transaction holds the write
// lock while the write waits for it, and those of the queue that start
// within the next 200ms wait behind it. Once start has run, the
// transaction commits, and its connection runs the batch as it gives the
// lock back, in a goroutine of its own. It gives the error of the write of
// the program once it returns.
func inBatchAfter(t *testing.T, db *sql.DB, start func()) <-chan error {
	t.Helper()
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS counts (n INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	wrote := make(chan error, 1)
	go func() {
		_, err := db.Exec(`INSERT INTO counts VALUES (1)`)
		wrote <- err
	}()
	time.Sleep(100 * time.Millisecond)
	start()
	time.Sleep(200 * time.Millisecond)
	committed := make(chan error, 1)
	go func() { committed <- tx.Commit() }()
	t.Cleanup(func() {
		if err := <-committed; err != nil {
			t.Error(err)
		}
	})
	return wrote
}

// eventually fails the test unless cond holds within d.
func eventually(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for !cond() {
		if time.Now().After(end) {
			t.Fatalf("not within %v: %s", d, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// recv gives the next value of ch, failing the test if none comes within
// 5 seconds.
func recv[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("not within 5s: %s", what)
		var zero T
		return zero
	}
}

// insert adds a row to the table of messages, as a process may leave it.
func insert(t *testing.T, db *sql.DB, queue string, state, attempt int, runAt time.Time, body string) int64 {
	t.Helper()
	res, err := db.Exec(`INSERT INTO `+defaultTable+` (queue, sub, state, attempt, run_at, token, body, published_at)
		VALUES (?, '', ?, ?, ?, 7, CAST(? AS BLOB), ?)`, queue, state, attempt, ms(runAt), body, ms(time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// rowOf gives the row of id.
func rowOf(t *testing.T, db *sql.DB, id int64) row {
	t.Helper()
	rs := rowsOf(t, db, defaultTable, "id = ?", id)
	if len(rs) != 1 {
		t.Fatalf("%d rows of id %d", len(rs), id)
	}
	return rs[0]
}

// The defaults are part of what the queue promises: the docs give them.
func TestConsumeDefaults(t *testing.T) {
	d := defaultTiming()
	l := defaultLimits()
	for _, c := range []struct {
		name       string
		have, want time.Duration
	}{
		{"MaxRun", defaultMaxRun, 30 * time.Minute},
		{"the longest backoff", maxBackoff, 24 * time.Hour},
		{"how long a key is kept once no subscription has the message", l.keepKey, 24 * time.Hour},
		{"how long a dead message is kept", l.deadFor, 30 * 24 * time.Hour},
		{"how long a message due waits to be taken before it is dead", l.stale, 7 * 24 * time.Hour},
		{"how often a process cleans up", l.every, time.Minute},
		{"the hold", d.lease, 30 * time.Second},
		{"the renewal of the holds", d.renew, 10 * time.Second},
		{"the poll", d.poll, time.Second},
		{"the wait for the handlers at shutdown", d.shutdown, 8 * time.Second},
		{"the wait for the handlers cancelled at shutdown", d.cancelled, time.Second},
		{"the wait for a handler cancelled at MaxRun", d.stuck, 30 * time.Second},
		{"how long the database may fail", d.giveUp, time.Minute},
	} {
		if c.have != c.want {
			t.Errorf("%s: %v, want %v", c.name, c.have, c.want)
		}
	}
	if defaultWorkers != 10 || defaultMaxAttempts != 20 || maxError != 4096 {
		t.Errorf("Workers %d, MaxAttempts %d, the error kept %d bytes: want 10, 20, 4096", defaultWorkers, defaultMaxAttempts, maxError)
	}
	if defaultAheadBytes != 16<<20 {
		t.Errorf("the messages taken ahead hold %d bytes, want 16 MiB", defaultAheadBytes)
	}
	if l.maxDead != 10000 || l.batch != 1000 {
		t.Errorf("dead messages kept %d, rows a statement of cleanup changes %d: want 10000, 1000", l.maxDead, l.batch)
	}
	for n := 1; n <= 30; n++ {
		s := math.Pow(float64(n), 4)
		lo := min(time.Duration(0.9*s*float64(time.Second)), 24*time.Hour)
		hi := min(time.Duration(1.1*s*float64(time.Second)), 24*time.Hour)
		if b0, b1 := backoff(n, 0), backoff(n, 1); b0 < lo-time.Millisecond || b0 > lo+time.Millisecond || b1 < hi-time.Millisecond || b1 > hi+time.Millisecond {
			t.Errorf("backoff after attempt %d: %v to %v, want %v to %v", n, b0, b1, lo, hi)
		}
		for range 100 {
			if b := d.backoff(n); b < lo || b > hi {
				t.Errorf("backoff after attempt %d: %v, want %v to %v", n, b, lo, hi)
			}
		}
	}
	var sum time.Duration
	for n := 1; n < defaultMaxAttempts; n++ {
		sum += backoff(n, 0.5)
	}
	t.Logf("the waits of a message that always fails: %v (%.2f days)", sum, sum.Hours()/24)
}

// Options that are wrong, and a subscription that is not there, are errors
// at once.
func TestConsumeOptions(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	named := newQueue(t, db, "orders", Subscriptions("email", "billing"))
	h := func(context.Context, *Message) error { return nil }
	for _, c := range []struct {
		name string
		q    *Queue
		h    func(context.Context, *Message) error
		opts []ConsumeOption
		want string
	}{
		{"no handler", q, nil, nil, "no handler"},
		{"no worker", q, h, []ConsumeOption{Workers(0)}, "Workers(0)"},
		{"less than no prefetch", q, h, []ConsumeOption{Prefetch(-1)}, "Prefetch(-1)"},
		{"too much prefetch", q, h, []ConsumeOption{Prefetch(maxPrefetch + 1)}, "Prefetch(1001)"},
		{"no attempt", q, h, []ConsumeOption{MaxAttempts(0)}, "MaxAttempts(0)"},
		{"no run", q, h, []ConsumeOption{MaxRun(0)}, "MaxRun(0s)"},
		{"no name", named, h, []ConsumeOption{Sub("")}, "Sub with no name"},
		{"a subscription not declared", named, h, []ConsumeOption{Sub("sms")}, `queue "orders" has no subscription "sms": it has billing, email`},
		{"a subscription of a queue with none", q, h, []ConsumeOption{Sub("email")}, `queue "jobs" has no subscription "email": it has none`},
		{"no subscription named", named, h, nil, `queue "orders" has named subscriptions, give one with Sub: billing, email`},
	} {
		done := make(chan error, 1)
		go func() { done <- c.q.Consume(context.Background(), c.h, c.opts...) }()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: %v, want an error with %q", c.name, err, c.want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: Consume runs, want an error at once", c.name)
		}
	}
}

// A message whose handler returns nil is handled once and deleted. The
// handler gets its ID, body, attempt and time of publishing.
func TestConsume(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	before := time.Now()
	for _, b := range []string{"a", "b", "c"} {
		publish(t, q, b)
	}
	after := time.Now()
	var mu sync.Mutex
	var got []Message
	r := consume(t, q, func(ctx context.Context, m *Message) error {
		mu.Lock()
		got = append(got, *m)
		mu.Unlock()
		return nil
	})
	eventually(t, 5*time.Second, "the table is empty", func() bool { return count(t, db, `SELECT count(*) FROM `+defaultTable) == 0 })
	start := time.Now()
	if err := r.stop(t, 5*time.Second); err != nil {
		t.Fatalf("Consume after its context ended: %v", err)
	}
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Fatalf("Consume with no handler running returned %v after its context ended, want at once", took)
	}
	slices.SortFunc(got, func(a, b Message) int { return int(a.ID - b.ID) })
	if len(got) != 3 {
		t.Fatalf("%d messages handled, want 3: %+v", len(got), got)
	}
	for i, m := range got {
		if m.ID != int64(i+1) || string(m.Body) != string(rune('a'+i)) || m.Attempt != 1 ||
			m.PublishedAt.Before(before.Truncate(time.Millisecond)) || m.PublishedAt.After(after) {
			t.Errorf("message %d: %+v", i, m)
		}
	}
}

// Messages are taken oldest first: by when they come due, then by the order
// they were published.
func TestConsumeOrder(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "later", Delay(300*time.Millisecond))
	for _, b := range []string{"a", "b", "c"} {
		publish(t, q, b)
	}
	got := make(chan string, 4)
	consume(t, q, func(ctx context.Context, m *Message) error {
		got <- string(m.Body)
		return nil
	}, Workers(1))
	var order []string
	for range 4 {
		select {
		case b := <-got:
			order = append(order, b)
		case <-time.After(5 * time.Second):
			t.Fatalf("handled %v, then nothing", order)
		}
	}
	if !slices.Equal(order, []string{"a", "b", "c", "later"}) {
		t.Fatalf("handled %v, want a, b, c, later", order)
	}
}

// Consume holds no more messages than it has workers: it takes one only
// for a worker that is free, and runs at most that many handlers.
func TestConsumeWorkers(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	for i := range 5 {
		publish(t, q, fmt.Sprint(i))
	}
	var running, most atomic.Int32
	release := make(chan struct{})
	consume(t, q, func(ctx context.Context, m *Message) error {
		n := running.Add(1)
		defer running.Add(-1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		<-release
		return nil
	}, Workers(2))
	eventually(t, 5*time.Second, "two handlers run", func() bool { return running.Load() == 2 })
	time.Sleep(100 * time.Millisecond)
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = 1`); n != 2 {
		t.Fatalf("%d messages held with two workers busy, want 2", n)
	}
	close(release)
	eventually(t, 5*time.Second, "the table is empty", func() bool { return count(t, db, `SELECT count(*) FROM `+defaultTable) == 0 })
	if most.Load() != 2 {
		t.Fatalf("%d handlers ran at once, want 2", most.Load())
	}
}

// A handled message with a key keeps the key, with no body, for 24 hours:
// the same key publishes nothing until then.
func TestConsumeKeyed(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "x", Dedup("k"))
	handled := make(chan time.Time, 2)
	consume(t, q, func(ctx context.Context, m *Message) error {
		handled <- time.Now()
		return nil
	})
	at := recv(t, handled, "the message is handled")
	eventually(t, 5*time.Second, "the message is handled", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = 2`) == 1
	})
	r := rowsOf(t, db, defaultTable, "1")[0]
	if len(r.body) != 0 || r.key.String != "k" || r.err.Valid {
		t.Fatalf("the row of a handled message with a key: %+v", r)
	}
	if keep := time.UnixMilli(r.runAt).Sub(at); keep < 24*time.Hour-time.Second || keep > 24*time.Hour+time.Second {
		t.Fatalf("the key is kept %v after the message was handled, want 24h", keep)
	}
	publish(t, q, "x again", Dedup("k"))
	time.Sleep(100 * time.Millisecond)
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable); n != 1 || len(handled) != 0 {
		t.Fatalf("%d rows and %d more handled after the key was published again, want 1 and none", n, len(handled))
	}
}

// A message whose handler fails comes again after the backoff of its
// attempt, with the error kept, until it was taken MaxAttempts times: then
// it is dead, with its last error.
func TestConsumeRetry(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "x")
	var mu sync.Mutex
	var calls []time.Time
	var attempts, backoffs []int
	consume(t, q, func(ctx context.Context, m *Message) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, time.Now())
		attempts = append(attempts, m.Attempt)
		return fmt.Errorf("boom %d", m.Attempt)
	}, MaxAttempts(3), timed(func(t *timing) {
		t.backoff = func(n int) time.Duration {
			mu.Lock()
			backoffs = append(backoffs, n)
			mu.Unlock()
			return time.Duration(n) * 200 * time.Millisecond
		}
	}))
	eventually(t, 5*time.Second, "the first failure is written", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = 0 AND attempt = 1`) == 1
	})
	r := rowsOf(t, db, defaultTable, "1")[0]
	mu.Lock()
	first := calls[0]
	mu.Unlock()
	if r.err.String != "boom 1" || time.UnixMilli(r.runAt).Before(first.Add(200*time.Millisecond)) {
		t.Fatalf("after the first failure: %+v, want error boom 1 and run_at 200ms after", r)
	}
	eventually(t, 5*time.Second, "the message is dead", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = 3`) == 1
	})
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(attempts, []int{1, 2, 3}) || !slices.Equal(backoffs, []int{1, 2}) {
		t.Fatalf("attempts %v with backoffs after %v, want 1, 2, 3 and 1, 2", attempts, backoffs)
	}
	for i := 1; i < len(calls); i++ {
		if d := calls[i].Sub(calls[i-1]); d < time.Duration(i)*200*time.Millisecond || d > time.Duration(i)*200*time.Millisecond+500*time.Millisecond {
			t.Errorf("attempt %d came %v after attempt %d, want %v", i+1, d, i, time.Duration(i)*200*time.Millisecond)
		}
	}
	r = rowsOf(t, db, defaultTable, "1")[0]
	var deadAt sql.NullInt64
	if err := db.QueryRow(`SELECT dead_at FROM `+defaultTable+` WHERE id = ?`, r.id).Scan(&deadAt); err != nil {
		t.Fatal(err)
	}
	if r.attempt != 3 || r.err.String != "boom 3" || !deadAt.Valid || deadAt.Int64 < ms(calls[2]) {
		t.Fatalf("the dead message: %+v, dead at %v", r, deadAt)
	}
}

// NoRetry makes the message dead at once, with its error.
func TestNoRetry(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "plain")
	publish(t, q, "wrapped")
	publish(t, q, "nil")
	var calls atomic.Int32
	consume(t, q, func(ctx context.Context, m *Message) error {
		calls.Add(1)
		switch string(m.Body) {
		case "plain":
			return NoRetry(errors.New("bad input"))
		case "wrapped":
			return fmt.Errorf("parse: %w", NoRetry(errors.New("bad input")))
		}
		return NoRetry(nil)
	})
	eventually(t, 5*time.Second, "three messages are dead", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = 3 AND attempt = 1 AND dead_at IS NOT NULL`) == 3
	})
	time.Sleep(100 * time.Millisecond)
	if calls.Load() != 3 {
		t.Fatalf("%d calls, want 3", calls.Load())
	}
	for i, want := range []string{"bad input", "parse: bad input", "queue: no retry"} {
		if r := rowsOf(t, db, defaultTable, "1")[i]; r.err.String != want {
			t.Errorf("message %s: error %q, want %q", r.body, r.err.String, want)
		}
	}
}

// RetryIn gives the message back until then, and the take does not count.
func TestRetryIn(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "x")
	var mu sync.Mutex
	var calls []time.Time
	var attempts []int
	consume(t, q, func(ctx context.Context, m *Message) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, time.Now())
		attempts = append(attempts, m.Attempt)
		if len(calls) < 3 {
			return fmt.Errorf("rate limited: %w", RetryIn(300*time.Millisecond))
		}
		return nil
	}, MaxAttempts(1))
	eventually(t, 5*time.Second, "the table is empty", func() bool { return count(t, db, `SELECT count(*) FROM `+defaultTable) == 0 })
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(attempts, []int{1, 1, 1}) {
		t.Fatalf("attempts %v, want 1, 1, 1", attempts)
	}
	for i := 1; i < len(calls); i++ {
		if d := calls[i].Sub(calls[i-1]); d < 300*time.Millisecond || d > 800*time.Millisecond {
			t.Errorf("call %d came %v after the one before, want 300ms", i+1, d)
		}
	}
}

// A handler that panics fails: the message comes again, and the row keeps
// the panic with its stack, cut to 4 KiB.
func TestConsumePanic(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "x")
	publish(t, q, "big")
	var attempts atomic.Int32
	consume(t, q, func(ctx context.Context, m *Message) error {
		if string(m.Body) == "big" {
			panic(strings.Repeat("é", 5000))
		}
		if attempts.Add(1) == 1 {
			panic("boom")
		}
		return nil
	}, MaxAttempts(2), timed(func(t *timing) { t.backoff = func(int) time.Duration { return 300 * time.Millisecond } }))
	eventually(t, 5*time.Second, "the panic is written", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE id = 1 AND state = 0 AND attempt = 1`) == 1
	})
	r := rowOf(t, db, 1)
	if !strings.HasPrefix(r.err.String, "panic: boom\n\n") || !strings.Contains(r.err.String, "TestConsumePanic") {
		t.Fatalf("the error of a panic: %q, want the panic and its stack", r.err.String)
	}
	eventually(t, 5*time.Second, "the message that panicked is handled", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE id = 1`) == 0
	})
	eventually(t, 5*time.Second, "the big panic is dead", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE id = 2 AND state = 3`) == 1
	})
	if e := rowOf(t, db, 2).err.String; len(e) > 4096 || len(e) < 4090 || !utf8.ValidString(e) || !strings.HasPrefix(e, "panic: éé") {
		t.Fatalf("the error of a big panic: %d bytes, valid UTF-8 %v, want 4 KiB at most", len(e), utf8.ValidString(e))
	}
}

// records is a slog.Handler that keeps the records.
type records struct {
	mu  sync.Mutex
	all []slog.Record
}

func (h *records) Enabled(context.Context, slog.Level) bool { return true }
func (h *records) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.all = append(h.all, r)
	h.mu.Unlock()
	return nil
}
func (h *records) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *records) WithGroup(string) slog.Handler      { return h }

// lines gives the records as level, message and attributes.
func (h *records) lines() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, r := range h.all {
		s := r.Level.String() + " " + r.Message
		r.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "error":
				line, _, _ := strings.Cut(a.Value.String(), "\n")
				s += " error=" + strconv.Quote(line)
			case "retry_in":
			default:
				s += " " + a.String()
			}
			return true
		})
		out = append(out, s)
	}
	return out
}

// With a Logger, each failure, panic and death is a record. Without one,
// Consume writes nothing, not even to the default logger.
func TestConsumeLogger(t *testing.T) {
	rs := &records{}
	def := &records{}
	old := slog.Default()
	slog.SetDefault(slog.New(def))
	defer slog.SetDefault(old)
	for _, logged := range []bool{true, false} {
		db := openDB(t)
		q := newQueue(t, db, "jobs")
		publish(t, q, "x")
		publish(t, q, "y")
		opts := []ConsumeOption{MaxAttempts(3), timed(func(t *timing) { t.backoff = func(int) time.Duration { return 10 * time.Millisecond } })}
		if logged {
			opts = append(opts, Logger(slog.New(rs)))
		}
		r := consume(t, q, func(ctx context.Context, m *Message) error {
			if string(m.Body) == "y" {
				return NoRetry(errors.New("bad"))
			}
			if m.Attempt == 2 {
				panic("boom")
			}
			return errors.New("failed")
		}, opts...)
		eventually(t, 5*time.Second, "both messages are dead", func() bool {
			return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = 3`) == 2
		})
		if err := r.stop(t, 5*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	got := rs.lines()
	slices.Sort(got)
	want := []string{
		`ERROR queue: handler panicked queue=jobs sub= id=1 attempt=2 error="panic: boom"`,
		`ERROR queue: message is dead queue=jobs sub= id=1 attempt=3 error="failed"`,
		`ERROR queue: message is dead queue=jobs sub= id=2 attempt=1 error="bad"`,
		`WARN queue: handler failed queue=jobs sub= id=1 attempt=1 error="failed"`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the records:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if l := def.lines(); len(l) != 0 {
		t.Fatalf("records with no Logger: %q", l)
	}
}

// A message whose hold ended before it had a result, as when the process
// that took it died, is taken again, and the take counts: a message taken
// MaxAttempts times is dead, without going to a handler. A Consume waits
// for a hold to end as for a message to come due, not for the poll.
func TestHoldEnded(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	now := time.Now()
	ended := insert(t, db, "jobs", stateTaken, 1, now.Add(-time.Millisecond), "ended")
	last := insert(t, db, "jobs", stateTaken, 3, now.Add(-time.Millisecond), "last")
	held := insert(t, db, "jobs", stateTaken, 1, now.Add(300*time.Millisecond), "held")
	type call struct {
		m  Message
		at time.Time
	}
	calls := make(chan call, 4)
	rs := &records{}
	tr := &takeTrace{}
	consume(t, q, func(ctx context.Context, m *Message) error {
		calls <- call{*m, time.Now()}
		return nil
	}, MaxAttempts(3), Logger(slog.New(rs)), tr.option())
	c := recv(t, calls, "a message is handled")
	if c.m.ID != ended || c.m.Attempt != 2 {
		t.Fatalf("first handled: %+v, want message %d at attempt 2", c.m, ended)
	}
	c = recv(t, calls, "a second message is handled")
	// The hold ends at the run_at the row has, in milliseconds: up to 1 ms
	// before now+300ms, as the millisecond is rounded down.
	ends := time.UnixMilli(ms(now.Add(300 * time.Millisecond)))
	if c.m.ID != held || c.m.Attempt != 2 || c.at.Before(ends) || c.at.After(now.Add(600*time.Millisecond)) {
		t.Fatalf("then handled: %+v %v after, want message %d at attempt 2 300ms after. Each step, from when it started: %s", c.m, c.at.Sub(now), held, tr.since(now))
	}
	r := rowOf(t, db, last)
	if r.state != stateDead || r.attempt != 3 || r.err.String != leaseEnded {
		t.Fatalf("the message taken for the last time: %+v, want it dead", r)
	}
	if l := rs.lines(); len(l) != 1 || !strings.Contains(l[0], "message is dead") || !strings.Contains(l[0], fmt.Sprintf("id=%d attempt=3", last)) {
		t.Fatalf("records: %q, want the death of message %d", l, last)
	}
	select {
	case c := <-calls:
		t.Fatalf("handled %+v too", c.m)
	case <-time.After(100 * time.Millisecond):
	}
}

// A commit of this process wakes Consume at once, a message published with
// a delay is taken when it comes due, and a message that another process
// commits is taken at the next poll.
func TestConsumeWakes(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	handled := make(chan time.Time, 1)
	consume(t, q, func(ctx context.Context, m *Message) error {
		handled <- time.Now()
		return nil
	})
	took := func(what string, after time.Time, lo, hi time.Duration) {
		t.Helper()
		select {
		case at := <-handled:
			if d := at.Sub(after); d < lo || d > hi {
				t.Errorf("%s: handled %v after, want %v to %v", what, d, lo, hi)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: not handled", what)
		}
	}
	for i := range 3 {
		time.Sleep(time.Duration(100+200*i) * time.Millisecond) // Consume sleeps
		start := time.Now()
		publish(t, q, "now")
		took("published", start, 0, 300*time.Millisecond)
	}
	start := time.Now()
	publish(t, q, "later", Delay(400*time.Millisecond))
	took("published with a delay", start, 400*time.Millisecond, 700*time.Millisecond)
	// A row written without the signal, as from another process.
	time.Sleep(100 * time.Millisecond)
	start = time.Now()
	insert(t, db, "jobs", stateWaiting, 0, start, "other")
	took("from another process", start, 0, 1200*time.Millisecond)
}

// Holds are renewed while handlers run: a message whose handler runs longer
// than the hold is not taken by another Consume.
//
// The holds last 500ms and are renewed each 100ms: a renewal has 300ms to
// commit before watchHold cancels the handlers, whose messages are then
// handled again, as Consume promises when the database is slow. On a disk
// other programs share a commit can take longer: on the CI runners, beside
// the tests of the other packages, one sync of the WAL took up to 1.5s, and
// on a linux machine with the same load one write of it took 280ms. So a
// try whose handlers were cancelled while the disk held the database, or
// the process could not run, for most of the time the renewal had runs
// again, up to three tries (renewOnce). A cancel with no such cause fails
// the test.
func TestRenew(t *testing.T) {
	for try := 1; ; try++ {
		err, held := renewOnce(t, 0)
		if err == nil {
			return
		}
		if held == "" || try == 3 {
			t.Fatalf("try %d: %v%s", try, err, held)
		}
		t.Logf("try %d: %v%s: it runs again", try, err, held)
	}
}

// A sync of the WAL longer than the time a renewal has cancels the
// handlers, which then run again, and renewOnce says why.
func TestRenewSlowSync(t *testing.T) {
	err, held := renewOnce(t, 700*time.Millisecond)
	if err == nil || held == "" {
		t.Fatalf("with a sync of 700ms: %v%s, want the handlers cancelled while the disk held the database", err, held)
	}
	t.Logf("%v%s", err, held)
}

// renewOnce runs TestRenew once, with the first sync of the WAL after the
// handlers started slowSync long when it is not zero. It gives what failed,
// nil when nothing did. When the handlers were cancelled as the hold could
// not be renewed (errHoldNotRenewed), held says why if, before each cancel,
// the disk held the database (a read, write, sync or truncate of one of its
// files over 10ms) or the process could not run (rt.starved) for at least
// 200ms of the 300ms the renewal had. Else held is "".
func renewOnce(t *testing.T, slowSync time.Duration) (err error, held string) {
	t.Helper()
	const lease, renew = 500 * time.Millisecond, 100 * time.Millisecond
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	for i := range 3 {
		publish(t, q, fmt.Sprint(i))
	}
	var path string
	if err := db.QueryRow(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&path); err != nil {
		t.Fatal(err)
	}
	rt := &roundTrace{}
	rt.beat(t)
	ops := map[vfs.Op]string{vfs.OpRead: "read", vfs.OpWrite: "write", vfs.OpSync: "sync", vfs.OpTruncate: "truncate"}
	watchIO(t, filepath.Dir(path), func(file string, op vfs.Op, start time.Time, took time.Duration) {
		if took <= 10*time.Millisecond {
			return
		}
		rt.mu.Lock()
		rt.syncs = append(rt.syncs, stallRec{from: start, to: start.Add(took), cpu: -1, sync: filepath.Base(file) + " " + ops[op]})
		rt.mu.Unlock()
	})
	var mu sync.Mutex
	var cancels []time.Time
	var calls atomic.Int32
	h := func(ctx context.Context, m *Message) error {
		calls.Add(1)
		select {
		case <-time.After(1500 * time.Millisecond):
			return nil
		case <-ctx.Done():
			if errors.Is(context.Cause(ctx), errHoldNotRenewed) {
				mu.Lock()
				cancels = append(cancels, time.Now())
				mu.Unlock()
			}
			return ctx.Err()
		}
	}
	short := timed(func(t *timing) { t.lease, t.renew = lease, renew })
	first := consume(t, q, h, Workers(3), short)
	eventually(t, 5*time.Second, "three handlers run", func() bool { return calls.Load() == 3 })
	if slowSync > 0 {
		var slowed atomic.Bool
		vfs.SetFault(func(p string, op vfs.Op) int {
			if op == vfs.OpSync && p == path+"-wal" && slowed.CompareAndSwap(false, true) {
				time.Sleep(slowSync)
			}
			return vfs.OK
		})
		t.Cleanup(func() { vfs.SetFault(nil) })
	}
	// One statement took them.
	if n := count(t, db, `SELECT count(DISTINCT token) FROM `+defaultTable+` WHERE state = 1`); n != 1 {
		t.Fatalf("the three messages were taken by %d takes, want 1", n)
	}
	second := consume(t, q, h, short)
	for end := time.Now().Add(5 * time.Second); count(t, db, `SELECT count(*) FROM `+defaultTable) != 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			err = fmt.Errorf("not within 5s: the table is empty, %d calls", calls.Load())
			break
		}
	}
	if err == nil && calls.Load() != 3 {
		err = fmt.Errorf("%d calls, want 3", calls.Load())
	}
	// The next try runs alone.
	for _, r := range []*running{first, second} {
		if err := r.stop(t, 30*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if err == nil || len(cancels) == 0 {
		return err, ""
	}
	// in is how much of s lies in [from, to].
	in := func(s stallRec, from, to time.Time) time.Duration {
		a, b := s.from, s.to
		if a.Before(from) {
			a = from
		}
		if b.After(to) {
			b = to
		}
		return max(b.Sub(a), 0)
	}
	had := lease - 2*renew
	spans := rt.starved()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	var why strings.Builder
	slices.SortFunc(cancels, func(a, b time.Time) int { return a.Compare(b) })
	for i, c := range cancels {
		if i > 0 && c.Sub(cancels[i-1]) < renew {
			continue // cancelled for the same renewal
		}
		from := c.Add(-had)
		var lost time.Duration
		for _, s := range spans {
			lost += in(s, from, c)
		}
		if lost < had-renew {
			return err, ""
		}
		var seen []string
		for _, s := range rt.syncs {
			if in(s, from, c) > 0 {
				seen = append(seen, fmt.Sprintf("%s %v", s.sync, s.to.Sub(s.from).Round(time.Millisecond)))
			}
		}
		for _, s := range rt.stalls {
			if s.starving() && in(s, from, c) > 0 {
				seen = append(seen, fmt.Sprintf("a stall %v", s.to.Sub(s.from).Round(time.Millisecond)))
			}
		}
		fmt.Fprintf(&why, "\n\tin the %v before a cancel, the disk held the database or the process could not run for %v: %s", had, lost.Round(time.Millisecond), strings.Join(seen, ", "))
	}
	return err, why.String()
}

// blocking is a handler that runs until its context ends, 3 seconds at
// most. It says when it starts, whether it runs, and the cause of the end
// of its context, nil when it did not end.
type blocking struct {
	started chan struct{}
	cause   chan error
	running atomic.Bool
}

func newBlocking() *blocking {
	return &blocking{started: make(chan struct{}, 1), cause: make(chan error, 1)}
}

func (b *blocking) h(ctx context.Context, m *Message) error {
	b.running.Store(true)
	b.started <- struct{}{}
	select {
	case <-ctx.Done():
	case <-time.After(3 * time.Second):
	}
	b.running.Store(false)
	b.cause <- context.Cause(ctx)
	return ctx.Err()
}

// shortHold has holds of 1s, renewed each 100ms: a renewal may come late
// by 800ms before a handler is cancelled for it.
var shortHold = timed(func(t *timing) { t.lease, t.renew = time.Second, 100*time.Millisecond })

// A handler whose message the queue's first subscriptions get while it
// runs has its context cancelled at the next renewal, with a cause that
// says so, before they take the message: a handler that stops then does
// not run it at once with theirs. So has a handler of dead messages.
func TestHandOverCancels(t *testing.T) {
	for _, dead := range []bool{false, true} {
		t.Run(fmt.Sprint("dead=", dead), func(t *testing.T) {
			t.Parallel()
			db := openDB(t)
			q := newQueue(t, db, "orders")
			opts := []ConsumeOption{shortHold}
			if dead {
				insertDead(t, db, "orders", "", time.Now(), "m", "")
				opts = append(opts, Dead())
			} else {
				publish(t, q, "m")
			}
			b := newBlocking()
			consume(t, q, b.h, append(opts, Workers(1))...)
			recv(t, b.started, "the handler of the default subscription runs")
			time.Sleep(1200 * time.Millisecond) // past its first hold
			a := newQueue(t, db, "orders", Subscriptions("a"))
			overlap := make(chan bool, 1)
			consume(t, a, func(ctx context.Context, m *Message) error {
				select {
				case overlap <- b.running.Load():
				default:
				}
				return nil
			}, append(opts, Sub("a"))...)
			if err := recv(t, b.cause, "the handler of the default subscription ends"); !errors.Is(err, errNotHeld) {
				t.Fatalf("the context of the handler ended with %v, want %v", err, errNotHeld)
			}
			if recv(t, overlap, "a runs the message") {
				t.Fatal("a ran the message while the handler of the default subscription ran it")
			}
		})
	}
}

// Unsubscribe removes the messages that handlers of the subscription run:
// their contexts are cancelled, with a cause that says so.
func TestUnsubscribeCancels(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "orders", Subscriptions("a"))
	publish(t, q, "m")
	b := newBlocking()
	r := consume(t, q, b.h, Sub("a"), shortHold)
	recv(t, b.started, "the handler runs")
	if err := q.Unsubscribe(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if err := recv(t, b.cause, "the handler ends"); !errors.Is(err, errNotHeld) {
		t.Fatalf("the context of the handler ended with %v, want %v", err, errNotHeld)
	}
	if err := r.wait(t, 5*time.Second); !errors.Is(err, errRemoved) {
		t.Fatalf("Consume returned %v, want %v", err, errRemoved)
	}
}

// Delete deletes a dead message that a handler of dead messages runs, with
// a key or not: the context of the handler is cancelled, with a cause that
// says so.
func TestDeleteCancels(t *testing.T) {
	for _, key := range []string{"", "k"} {
		t.Run("key="+key, func(t *testing.T) {
			db := openDB(t)
			q := newQueue(t, db, "orders")
			id := insertDead(t, db, "orders", "", time.Now(), "m", key)
			b := newBlocking()
			consume(t, q, b.h, Dead(), shortHold)
			recv(t, b.started, "the handler runs")
			if n, err := q.Delete(t.Context(), id); err != nil || n != 1 {
				t.Fatalf("deleted %d: %v, want 1", n, err)
			}
			if err := recv(t, b.cause, "the handler ends"); !errors.Is(err, errNotHeld) {
				t.Fatalf("the context of the handler ended with %v, want %v", err, errNotHeld)
			}
		})
	}
}

// refuseRenewals has each renewal of the holds fail until the test ends, as
// when the database fails, also one that would find no message held.
func refuseRenewals(t *testing.T) {
	f := func() error { return errors.New("renewal refused") }
	renewHook.Store(&f)
	t.Cleanup(func() { renewHook.Store(nil) })
}

// When its hold cannot be renewed, a handler has its context cancelled
// once the hold would end before the next renewal, with a cause that says
// so: before the hold ends, so that a handler that stops then is done
// before another Consume may take the message.
func TestHoldNotRenewed(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "orders")
	publish(t, q, "m")
	type end struct {
		cause error
		at    time.Time
	}
	started, ended := make(chan struct{}, 1), make(chan end, 1)
	consume(t, q, func(ctx context.Context, m *Message) error {
		started <- struct{}{}
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
		ended <- end{context.Cause(ctx), time.Now()}
		return ctx.Err()
	}, Workers(1), shortHold)
	recv(t, started, "the handler runs")
	refuseRenewals(t)
	time.Sleep(200 * time.Millisecond) // a renewal that ran as they began to fail is done
	runAt := time.UnixMilli(int64(count(t, db, `SELECT run_at FROM `+defaultTable+` WHERE state = 1`)))
	e := recv(t, ended, "the handler ends")
	if !errors.Is(e.cause, errHoldNotRenewed) {
		t.Fatalf("the context of the handler ended with %v, want %v", e.cause, errHoldNotRenewed)
	}
	if left := runAt.Sub(e.at); left < 50*time.Millisecond {
		t.Fatalf("the context of the handler ended %v before the hold, want a renewal (100ms) before", left)
	}
}

// When the queue gets its first subscriptions while the hold of a message
// of the default subscription cannot be renewed, its handler still has its
// context cancelled before the subscriptions take the message.
func TestHandOverHoldNotRenewed(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "orders")
	publish(t, q, "m")
	b := newBlocking()
	consume(t, q, b.h, Workers(1), shortHold)
	recv(t, b.started, "the handler of the default subscription runs")
	refuseRenewals(t)
	a := newQueue(t, db, "orders", Subscriptions("a"))
	overlap := make(chan bool, 1)
	consume(t, a, func(ctx context.Context, m *Message) error {
		select {
		case overlap <- b.running.Load():
		default:
		}
		return nil
	}, Sub("a"), shortHold)
	if err := recv(t, b.cause, "the handler of the default subscription ends"); !errors.Is(err, errHoldNotRenewed) {
		t.Fatalf("the context of the handler ended with %v, want %v", err, errHoldNotRenewed)
	}
	if recv(t, overlap, "a runs the message") {
		t.Fatal("a ran the message while the handler of the default subscription ran it")
	}
}

// The result of a handler whose message is no longer held for it is not
// written, and its record says so: not that the message comes again, and
// also when the handler handled it.
func TestNotHeldRecord(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint("fail=", fail), func(t *testing.T) {
			db := openDB(t)
			q := newQueue(t, db, "orders")
			id := insertDead(t, db, "orders", "", time.Now(), "m", "")
			b := newBlocking()
			rs := &records{}
			r := consume(t, q, func(ctx context.Context, m *Message) error {
				if err := b.h(ctx, m); fail {
					return err
				}
				return nil
			}, Dead(), shortHold, Logger(slog.New(rs)))
			recv(t, b.started, "the handler runs")
			if n, err := q.Delete(t.Context(), id); err != nil || n != 1 {
				t.Fatalf("deleted %d: %v, want 1", n, err)
			}
			recv(t, b.cause, "the handler ends")
			if err := r.stop(t, 5*time.Second); err != nil {
				t.Fatal(err)
			}
			e := ""
			if fail {
				e = context.Canceled.Error()
			}
			want := []string{fmt.Sprintf(`WARN queue: result not written: the message is no longer held for this handler queue=orders sub= id=%d attempt=1 error=%q`, id, e)}
			if got := rs.lines(); !slices.Equal(got, want) {
				t.Fatalf("the records:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

// A renewal that works after some that failed says the database works
// again: with each worker busy, Consume does not give up on it. The first
// two renewals fail, 50ms apart, with 300ms before Consume gives up. The
// failures end with no write of the test, which on a slow disk could come
// after those 300ms.
func TestRenewRecovers(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "x")
	var renewals atomic.Int32
	f := func() error {
		if renewals.Add(1) <= 2 {
			return errors.New("renewal refused")
		}
		return nil
	}
	renewHook.Store(&f)
	t.Cleanup(func() { renewHook.Store(nil) })
	started := make(chan struct{}, 1)
	r := consume(t, q, func(ctx context.Context, m *Message) error {
		started <- struct{}{}
		select {
		case <-time.After(time.Second):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}, Workers(1), timed(func(t *timing) {
		t.renew, t.poll, t.giveUp, t.shutdown = 50*time.Millisecond, 10*time.Millisecond, 300*time.Millisecond, 0
	}))
	recv(t, started, "the handler runs")
	eventually(t, 5*time.Second, "the message is handled, or Consume returns", func() bool {
		select {
		case <-r.ended:
			return true
		default:
			return count(t, db, `SELECT count(*) FROM `+defaultTable) == 0
		}
	})
	select {
	case <-r.ended:
		t.Fatalf("Consume returned %v once renewals worked again", r.err)
	default:
	}
	if n := renewals.Load(); n < 3 {
		t.Fatalf("%d renewals, want 2 that failed and then one that worked", n)
	}
	if err := r.stop(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}
}

// When a message is due by Go's clock and not by SQLite's, as when a
// program gives SQLite a clock of its own, Consume does not try to take it
// again and again: after a take that finds nothing it waits a little.
func TestTakeFindsNothing(t *testing.T) {
	var reads atomic.Int64
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "q.db"),
		sqlite.WithFunction("unixepoch", 1, func([]driver.Value) (driver.Value, error) {
			reads.Add(1)
			return int64(0), nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		waitRounds()
		db.Close()
	})
	q := newQueue(t, db, "jobs")
	publish(t, q, "x")
	r := consume(t, q, func(context.Context, *Message) error { return nil })
	time.Sleep(500 * time.Millisecond)
	// A take reads the clock twice, and Consume waits 100ms after one that
	// found nothing.
	if n := reads.Load(); n > 30 {
		t.Fatalf("SQLite's clock was read %d times in 500ms", n)
	}
	if err := r.stop(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}
}

// A Consume that stops while its take runs does not interrupt it: an
// interrupt would roll back the whole batch of group commit, and a write
// of the program that ran before the take in the batch would fail with
// SQLITE_ABORT_ROLLBACK. The take runs to its end, and what it took goes
// back at once, as if it was not taken: no message is lost or left held.
func TestStopDoesNotInterruptTake(t *testing.T) {
	db, b := blockingDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "m")
	if _, err := db.Exec(`CREATE TRIGGER taking AFTER UPDATE ON ` + defaultTable + `
		WHEN OLD.state = 0 AND NEW.state = 1 BEGIN SELECT block(); END`); err != nil {
		t.Fatal(err)
	}
	var r *running
	wrote := inBatchAfter(t, db, func() {
		r = consume(t, q, func(context.Context, *Message) error {
			t.Error("a message was handled after Consume stopped")
			return nil
		})
	})
	recv(t, b.in, "the take runs")
	r.cancel()
	time.Sleep(100 * time.Millisecond) // an interrupt would have come
	close(b.release)
	if err := recv(t, wrote, "the write of the program returns"); err != nil {
		t.Fatalf("the write of the program, in a batch with the take: %v", err)
	}
	if err := r.wait(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	var state, attempt int
	if err := db.QueryRow(`SELECT state, attempt FROM `+defaultTable).Scan(&state, &attempt); err != nil {
		t.Fatal(err)
	}
	if state != stateWaiting || attempt != 0 {
		t.Fatalf("the message is in state %d, attempt %d, want waiting (0), its take not counted", state, attempt)
	}
}

// SQLite's clock in this driver is Go's: the time a statement runs at lies
// between the times Go reads before and after it, to the millisecond.
func TestNowMS(t *testing.T) {
	db := openDB(t)
	for range 100 {
		before := time.Now().UnixMilli()
		var now int64
		if err := db.QueryRow(`SELECT ` + nowMS).Scan(&now); err != nil {
			t.Fatal(err)
		}
		after := time.Now().UnixMilli()
		if now < before || now > after {
			t.Fatalf("SQLite says %d, between %d and %d by Go", now, before, after)
		}
	}
}

// A hold lasts from when the take runs, not from when it began to wait: a
// take that waited for the write lock longer than the hold still holds its
// messages, and another Consume neither takes them nor makes them dead
// before the first gets them.
func TestTakeWaits(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "x")
	tx, err := db.Begin() // holds the write lock
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	short := timed(func(t *timing) { t.lease, t.renew = 300*time.Millisecond, 100*time.Millisecond })
	handled := make(chan struct{}, 2)
	h := func(ctx context.Context, m *Message) error {
		handled <- struct{}{}
		return nil
	}
	consume(t, q, h, short, MaxAttempts(1))
	consume(t, q, h, short, MaxAttempts(1))
	time.Sleep(800 * time.Millisecond) // both take and wait for the lock
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	recv(t, handled, "the message is handled")
	eventually(t, 5*time.Second, "the table is empty", func() bool { return count(t, db, `SELECT count(*) FROM `+defaultTable) == 0 })
	select {
	case <-handled:
		t.Fatal("the message was handled twice")
	case <-time.After(300 * time.Millisecond):
	}
}

// A renewal holds from when it runs, not from when it began to wait for the
// write lock.
func TestRenewWaits(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "x")
	lease := time.Second
	short := timed(func(t *timing) { t.lease, t.renew, t.shutdown = lease, 100*time.Millisecond, 0 })
	started := make(chan struct{}, 1)
	consume(t, q, func(ctx context.Context, m *Message) error {
		started <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}, short, Workers(1))
	recv(t, started, "the handler runs")
	tx, err := db.Begin() // holds the write lock
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	runAt := func() int64 {
		return int64(count(t, db, `SELECT run_at FROM `+defaultTable+` WHERE state = 1`))
	}
	held := runAt()
	time.Sleep(500 * time.Millisecond) // longer than a renewal, shorter than the hold less one
	free := time.Now()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var renewed int64
	eventually(t, 5*time.Second, "the hold is renewed", func() bool {
		renewed = runAt()
		return renewed != held
	})
	if want := free.Add(lease).UnixMilli(); renewed < want {
		t.Fatalf("renewed until %v, before %v: the lock was freed at %v", time.UnixMilli(renewed), time.UnixMilli(want), free)
	}
}

// takeTrace keeps how long each take of a Consume ran, and each read of
// what it took, for the message of a test that fails on a wait.
type takeTrace struct {
	mu    sync.Mutex
	steps []traceStep
}

type traceStep struct {
	step  string
	start time.Time
	d     time.Duration
}

// option gives the ConsumeOption that has a Consume tell tr.
func (tr *takeTrace) option() ConsumeOption {
	return consumeFunc(func(c *consumeConfig) {
		c.trace = func(step string, start time.Time, d time.Duration) {
			tr.mu.Lock()
			tr.steps = append(tr.steps, traceStep{step, start, d})
			tr.mu.Unlock()
		}
	})
}

// lastTake gives when the last statement of a take that started before t,
// or at the same reading of the clock, started, or the zero time.
func (tr *takeTrace) lastTake(t time.Time) time.Time {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var last time.Time
	for _, s := range tr.steps {
		if s.step == "take" && !s.start.After(t) && s.start.After(last) {
			last = s.start
		}
	}
	return last
}

// A take whose start reads the same clock as the call of its handler still
// counts: on windows the clock moves in steps, and a take and its read can
// run within one.
func TestLastTakeSameTime(t *testing.T) {
	at := time.Now()
	tr := &takeTrace{steps: []traceStep{
		{"take", at.Add(-time.Second), 0},
		{"fetch", at, 0},
		{"take", at, 0},
		{"take", at.Add(time.Millisecond), 0},
	}}
	if got := tr.lastTake(at); !got.Equal(at) {
		t.Fatalf("lastTake: %v, want the take that started at %v", got, at)
	}
}

// since gives each step, when it started after t and how long it ran.
func (tr *takeTrace) since(t time.Time) string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var out []string
	for _, s := range tr.steps {
		out = append(out, fmt.Sprintf("%s at %v for %v", s.step, s.start.Sub(t).Round(100*time.Microsecond), s.d.Round(100*time.Microsecond)))
	}
	return strings.Join(out, ", ")
}

func (tr *takeTrace) String() string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var out []string
	for _, s := range tr.steps {
		out = append(out, fmt.Sprintf("%s %v", s.step, s.d.Round(10*time.Microsecond)))
	}
	return strings.Join(out, ", ")
}

// Past MaxRun, the context of a handler ends, the attempt is a failure, and
// the hold is not renewed: a handler that ignores its context keeps its
// worker, and its message is taken again once the hold ends. The hold of
// the first part is long, so that only MaxRun ends the contexts: with one
// of 300ms, a take and its read that ran more than 150ms would leave the
// handler less than MaxRun before watchHold cancels it. A failure says how
// long each take and each read ran.
func TestMaxRun(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	backoff := func(int) time.Duration { return 200 * time.Millisecond }
	long := timed(func(t *timing) { t.lease, t.renew, t.backoff = 10*time.Second, time.Second, backoff })
	short := timed(func(t *timing) { t.lease, t.renew, t.backoff = 300*time.Millisecond, 50*time.Millisecond, backoff })
	publish(t, q, "obeys")
	var mu sync.Mutex
	var causes []error
	tr := &takeTrace{}
	r := consume(t, q, func(ctx context.Context, m *Message) error {
		<-ctx.Done()
		mu.Lock()
		causes = append(causes, context.Cause(ctx))
		mu.Unlock()
		return ctx.Err()
	}, MaxRun(100*time.Millisecond), MaxAttempts(2), long, tr.option())
	eventually(t, 5*time.Second, "the message is dead", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = 3 AND attempt = 2`) == 1
	})
	if e := rowsOf(t, db, defaultTable, "1")[0].err.String; e != "queue: the handler ran past MaxRun (100ms): context deadline exceeded" {
		t.Fatalf("the error: %q. Takes: %v", e, tr)
	}
	mu.Lock()
	if len(causes) != 2 || !errors.Is(causes[0], errMaxRun) {
		t.Fatalf("the causes of the end of the contexts: %v. Takes: %v", causes, tr)
	}
	mu.Unlock()
	if err := r.stop(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}

	// A handler that ignores its context.
	if _, err := db.Exec(`DELETE FROM ` + defaultTable); err != nil {
		t.Fatal(err)
	}
	publish(t, q, "ignores")
	release := make(chan struct{})
	defer close(release)
	type call struct {
		m  Message
		at time.Time
	}
	calls := make(chan call, 2)
	var running, most atomic.Int32
	tr = &takeTrace{}
	consume(t, q, func(ctx context.Context, m *Message) error {
		n := running.Add(1)
		defer running.Add(-1)
		if n > most.Load() {
			most.Store(n)
		}
		calls <- call{*m, time.Now()}
		if m.Attempt == 1 {
			<-release
		}
		return nil
	}, MaxRun(100*time.Millisecond), Workers(2), short, tr.option())
	first := recv(t, calls, "the message is taken")
	second := recv(t, calls, "the message is taken again")
	// The hold was renewed until MaxRun, and ended up to 300ms after. It
	// counts from when the statement of the take runs: from when it
	// started at the earliest, before the take committed and the handler
	// was called.
	taken := tr.lastTake(first.at)
	if d := second.at.Sub(taken); second.m.Attempt != 2 || d < 300*time.Millisecond || d > 800*time.Millisecond {
		t.Fatalf("taken again at attempt %d %v after the first take started, want attempt 2 after MaxRun and the hold. Takes: %v", second.m.Attempt, d, tr)
	}
	eventually(t, 5*time.Second, "the message is handled", func() bool { return count(t, db, `SELECT count(*) FROM `+defaultTable) == 0 })
	if running.Load() != 1 || most.Load() != 2 {
		t.Fatalf("%d handlers run, %d at most, want 1 and 2", running.Load(), most.Load())
	}
}

// When each worker is held by a handler past MaxRun that does not return,
// Consume returns an error, so that the process stops and is restarted.
func TestConsumeStuck(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "a")
	publish(t, q, "b")
	release := make(chan struct{})
	defer close(release)
	var started atomic.Int32
	start := time.Now()
	r := consume(t, q, func(ctx context.Context, m *Message) error {
		started.Add(1)
		<-release
		return nil
	}, Workers(2), MaxRun(100*time.Millisecond), timed(func(t *timing) { t.stuck = 200 * time.Millisecond }))
	err := r.wait(t, 5*time.Second)
	if took := time.Since(start); err == nil || !strings.Contains(err.Error(), "MaxRun") || took < 300*time.Millisecond || took > 1500*time.Millisecond {
		t.Fatalf("Consume with each worker stuck: %v after %v, want an error after 300ms", err, took)
	}
	if started.Load() != 2 {
		t.Fatalf("%d handlers started, want 2", started.Load())
	}
}

// At shutdown, Consume takes nothing new and gives the handlers time to
// return. A result that comes in that time is written. Then the handlers
// are cancelled: the messages of those that return are given back at once,
// with the take not counted, and those of the handlers that do not return
// stay held until their holds end.
func TestShutdown(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	ids := map[string]int64{}
	for _, b := range []string{"done", "fails", "obeys", "ignores"} {
		publish(t, q, b)
		ids[b] = int64(len(ids) + 1)
	}
	stopping := make(chan struct{})
	release, late := make(chan struct{}), make(chan struct{})
	free := sync.OnceFunc(func() { close(release) })
	t.Cleanup(free)
	var started atomic.Int32
	opts := []ConsumeOption{Workers(4), timed(func(t *timing) {
		t.shutdown, t.cancelled = 300*time.Millisecond, 200*time.Millisecond
		t.lease, t.renew = time.Second, 100*time.Millisecond
		t.backoff = func(int) time.Duration { return time.Hour }
	})}
	a := consume(t, q, func(ctx context.Context, m *Message) error {
		started.Add(1)
		switch string(m.Body) {
		case "done":
			<-stopping
			time.Sleep(50 * time.Millisecond)
			return nil
		case "fails":
			<-stopping
			time.Sleep(50 * time.Millisecond)
			return errors.New("failed")
		case "obeys":
			<-ctx.Done()
			return ctx.Err()
		}
		<-release
		defer close(late)
		return nil
	}, opts...)
	eventually(t, 5*time.Second, "four handlers run", func() bool { return started.Load() == 4 })
	stop := time.Now()
	a.cancel()
	close(stopping)
	publish(t, q, "new")
	ids["new"] = 5
	if err := a.wait(t, 5*time.Second); err != nil {
		t.Fatalf("Consume at shutdown: %v", err)
	}
	if took := time.Since(stop); took < 500*time.Millisecond || took > time.Second {
		t.Fatalf("Consume returned %v after its context ended, want 500ms: 300ms for the handlers, 200ms for those cancelled", took)
	}
	returned := time.Now()
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE id = ?`, ids["done"]); n != 0 {
		t.Fatal("the message handled at shutdown is still there")
	}
	if r := rowOf(t, db, ids["fails"]); r.state != stateWaiting || r.attempt != 1 || r.err.String != "failed" {
		t.Fatalf("the message that failed at shutdown: %+v", r)
	}
	if r := rowOf(t, db, ids["obeys"]); r.state != stateWaiting || r.attempt != 0 || time.UnixMilli(r.runAt).After(returned) {
		t.Fatalf("the message given back: %+v, want it waiting now with no attempt", r)
	}
	ignored := rowOf(t, db, ids["ignores"])
	holdEnds := time.UnixMilli(ignored.runAt)
	if ignored.state != stateTaken || ignored.attempt != 1 || holdEnds.Before(returned.Add(500*time.Millisecond)) {
		t.Fatalf("the message of the handler that does not return: %+v, want it held for most of a second", ignored)
	}
	if r := rowOf(t, db, ids["new"]); r.state != stateWaiting || r.attempt != 0 {
		t.Fatalf("the message published at shutdown: %+v, want it not taken", r)
	}
	// What the handler returns once Consume returned is not written.
	free()
	recv(t, late, "the handler that does not return returns")
	time.Sleep(100 * time.Millisecond)
	if r := rowOf(t, db, ids["ignores"]); r.state != stateTaken || r.runAt != ignored.runAt {
		t.Fatalf("after its handler returned nil once Consume returned: %+v, want it held as before", r)
	}

	type call struct {
		body string
		at   time.Time
	}
	calls := make(chan call, 4)
	tr := &takeTrace{}
	again := time.Now()
	consume(t, q, func(ctx context.Context, m *Message) error {
		calls <- call{string(m.Body), time.Now()}
		return nil
	}, append(opts, tr.option())...)
	got := map[string]time.Time{}
	for range 3 {
		select {
		case c := <-calls:
			got[c.body] = c.at
		case <-time.After(5 * time.Second):
			t.Fatalf("handled %v, then nothing", got)
		}
	}
	// From when the next Consume starts: the checks and the sleep above are
	// the test's own. A hold or a backoff would keep it a second or an hour.
	if d := got["obeys"].Sub(again); d > 200*time.Millisecond {
		t.Errorf("the message given back was taken %v after the next Consume started (%v after the first returned), want at once. Each step, from when it started: %s", d, got["obeys"].Sub(returned), tr.since(again))
	}
	if got["ignores"].Before(holdEnds) {
		t.Errorf("the message of the handler that does not return was taken %v before its hold ended", holdEnds.Sub(got["ignores"]))
	}
	if _, ok := got["new"]; !ok {
		t.Errorf("handled %v, want obeys, ignores and new", got)
	}
}

// When the database is closed, Consume returns at once, and cancels the
// handlers that run.
func TestConsumeClosed(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "x")
	cancelled := make(chan error, 1)
	r := consume(t, q, func(ctx context.Context, m *Message) error {
		<-ctx.Done()
		cancelled <- context.Cause(ctx)
		return ctx.Err()
	})
	eventually(t, 5*time.Second, "the message is taken", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = 1`) == 1
	})
	start := time.Now()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	err := r.wait(t, 5*time.Second)
	if took := time.Since(start); err == nil || !strings.Contains(err.Error(), "database is closed") || took > 1500*time.Millisecond {
		t.Fatalf("Consume when the database is closed: %v after %v", err, took)
	}
	select {
	case cause := <-cancelled:
		if !errors.Is(cause, errClosed) {
			t.Fatalf("the handler was cancelled by %v", cause)
		}
	case <-time.After(time.Second):
		t.Fatal("the handler was not cancelled")
	}
	if err := q.Consume(t.Context(), func(context.Context, *Message) error { return nil }); err == nil || !strings.Contains(err.Error(), "database is closed") {
		t.Fatalf("Consume on a closed database: %v", err)
	}
}

// When the database fails, Consume tries again: it goes on when the
// database works again, and returns the error once it failed for giveUp.
func TestConsumeFails(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	fail := `CREATE TRIGGER fail BEFORE UPDATE ON ` + defaultTable + ` BEGIN SELECT RAISE(ABORT, 'disk is full'); END`
	if _, err := db.Exec(fail); err != nil {
		t.Fatal(err)
	}
	publish(t, q, "x")
	short := timed(func(t *timing) {
		t.giveUp = 500 * time.Millisecond
		t.retryWait = [2]time.Duration{10 * time.Millisecond, 50 * time.Millisecond}
	})
	handled := make(chan struct{}, 2)
	r := consume(t, q, func(ctx context.Context, m *Message) error {
		handled <- struct{}{}
		return nil
	}, short)
	time.Sleep(300 * time.Millisecond)
	if _, err := db.Exec(`DROP TRIGGER fail`); err != nil {
		t.Fatal(err)
	}
	select {
	case <-handled:
	case <-time.After(5 * time.Second):
		t.Fatal("not handled once the database works again")
	}
	time.Sleep(300 * time.Millisecond)
	select {
	case <-r.ended:
		t.Fatalf("Consume returned %v after the database worked again", r.err)
	default:
	}
	if _, err := db.Exec(fail); err != nil {
		t.Fatal(err)
	}
	publish(t, q, "y")
	start := time.Now()
	err := r.wait(t, 5*time.Second)
	if took := time.Since(start); err == nil || !strings.Contains(err.Error(), "disk is full") || took < 500*time.Millisecond || took > 1500*time.Millisecond {
		t.Fatalf("Consume with the database failing: %v after %v, want the error after 500ms", err, took)
	}
}

// Consume handles its own subscription only.
func TestConsumeSub(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "orders", Subscriptions("email", "billing"))
	other := newQueue(t, db, "other")
	publish(t, q, "1")
	publish(t, q, "2")
	publish(t, other, "x")
	var mu sync.Mutex
	var got []string
	consume(t, q, func(ctx context.Context, m *Message) error {
		mu.Lock()
		got = append(got, string(m.Body))
		mu.Unlock()
		return nil
	}, Sub("email"))
	eventually(t, 5*time.Second, "the messages of email are handled", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE sub = 'email'`) == 0
	})
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	slices.Sort(got)
	if !slices.Equal(got, []string{"1", "2"}) {
		t.Fatalf("handled %v, want 1 and 2", got)
	}
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = 0 AND attempt = 0`); n != 3 {
		t.Fatalf("%d messages of the others waiting, want 3", n)
	}
}

// What a handler returns once its context was cancelled decides its message
// as at any other time, but for the cause. At shutdown, an error gives the
// message back at once and RetryIn after its wait, with the take not
// counted. Past MaxRun, they are a failure. Either way nil handles it,
// NoRetry makes it dead, and a panic is a failure.
func TestCancelledResults(t *testing.T) {
	results := map[string]func() error{
		"nil":      func() error { return nil },
		"error":    func() error { return errors.New("stopped") },
		"no retry": func() error { return NoRetry(errors.New("bad")) },
		"retry in": func() error { return RetryIn(time.Hour) },
		"panic":    func() error { panic("boom") },
	}
	const gone = -1
	type want struct {
		state, attempt int
		err            string // how the error starts
		later          bool   // it comes again in an hour, not at once
	}
	for _, c := range []struct {
		name   string
		maxRun bool
		want   map[string]want
	}{
		{"shutdown", false, map[string]want{
			"nil":      {gone, 0, "", false},
			"error":    {stateWaiting, 0, "", false},
			"no retry": {stateDead, 1, "bad", false},
			"retry in": {stateWaiting, 0, "", true},
			"panic":    {stateWaiting, 1, "panic: boom\n\n", true},
		}},
		{"MaxRun", true, map[string]want{
			"nil":      {gone, 0, "", false},
			"error":    {stateWaiting, 1, "queue: the handler ran past MaxRun (100ms): stopped", true},
			"no retry": {stateDead, 1, "bad", false},
			"retry in": {stateWaiting, 1, "queue: the handler ran past MaxRun (100ms): queue: retry in 1h0m0s", true},
			"panic":    {stateWaiting, 1, "queue: the handler ran past MaxRun (100ms): panic: boom\n\n", true},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := openDB(t)
			q := newQueue(t, db, "jobs")
			names := slices.Sorted(maps.Keys(results))
			for _, n := range names {
				publish(t, q, n)
			}
			var started atomic.Int32
			opts := []ConsumeOption{Workers(len(names)), timed(func(t *timing) {
				t.shutdown, t.cancelled = 100*time.Millisecond, time.Second
				t.backoff = func(int) time.Duration { return time.Hour }
			})}
			if c.maxRun {
				opts = append(opts, MaxRun(100*time.Millisecond))
			}
			r := consume(t, q, func(ctx context.Context, m *Message) error {
				started.Add(1)
				<-ctx.Done()
				return results[string(m.Body)]()
			}, opts...)
			eventually(t, 5*time.Second, "each handler runs", func() bool { return int(started.Load()) == len(names) })
			if c.maxRun {
				eventually(t, 5*time.Second, "each message has a result", func() bool {
					return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = 1`) == 0
				})
			} else if err := r.stop(t, 5*time.Second); err != nil {
				t.Fatal(err)
			}
			for i, n := range names {
				w := c.want[n]
				rs := rowsOf(t, db, defaultTable, "id = ?", i+1)
				switch {
				case w.state == gone && len(rs) != 0:
					t.Errorf("%s: %+v, want it handled", n, rs[0])
				case w.state == gone:
				case len(rs) != 1 || rs[0].state != w.state || rs[0].attempt != w.attempt || !strings.HasPrefix(rs[0].err.String, w.err):
					t.Errorf("%s: %+v, want state %d, attempt %d and an error that starts %q", n, rs, w.state, w.attempt, w.err)
				case w.state == stateWaiting && (rs[0].runAt > ms(time.Now().Add(30*time.Minute))) != w.later:
					t.Errorf("%s: comes again at %v, in an hour %v", n, time.UnixMilli(rs[0].runAt), w.later)
				}
			}
		})
	}
}

// When the subscriptions cannot be read as Consume starts, it tries again as
// for any failure of the database: it goes on once the database works, and
// returns the error once it failed for giveUp.
func TestConsumeStartFails(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "x")
	rename := func(from, to string) {
		t.Helper()
		if _, err := db.Exec(`ALTER TABLE ` + from + ` RENAME TO ` + to); err != nil {
			t.Fatal(err)
		}
	}
	short := timed(func(t *timing) {
		t.giveUp = 500 * time.Millisecond
		t.retryWait = [2]time.Duration{10 * time.Millisecond, 50 * time.Millisecond}
	})
	handled := make(chan struct{}, 1)
	h := func(ctx context.Context, m *Message) error {
		handled <- struct{}{}
		return nil
	}
	rename(defaultTable+"_subs", "hidden")
	r := consume(t, q, h, short)
	time.Sleep(200 * time.Millisecond)
	select {
	case <-r.ended:
		t.Fatalf("Consume returned %v as the database failed", r.err)
	default:
	}
	rename("hidden", defaultTable+"_subs")
	recv(t, handled, "the message is handled once the database works")
	if err := r.stop(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}

	rename(defaultTable+"_subs", "hidden")
	start := time.Now()
	err := consume(t, q, h, short).wait(t, 5*time.Second)
	if took := time.Since(start); err == nil || !strings.Contains(err.Error(), "no such table") || took < 500*time.Millisecond || took > 1500*time.Millisecond {
		t.Fatalf("Consume with the database failing as it starts: %v after %v, want the error after 500ms", err, took)
	}
}

// A take that waits for the write lock as ctx ends does not run, and
// Consume does not wait for it: it returns at once, while a transaction of
// the program holds the lock for longer. The message was never taken.
func TestConsumeEndsTaking(t *testing.T) {
	db := openDB(t, "_pragma=busy_timeout(10000)")
	q := newQueue(t, db, "jobs")
	publish(t, q, "x")
	tx, err := db.Begin() // holds the write lock
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	r := consume(t, q, func(context.Context, *Message) error {
		t.Error("a message was handled after Consume stopped")
		return nil
	})
	time.Sleep(300 * time.Millisecond) // the take waits for the lock
	start := time.Now()
	if err := r.stop(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("Consume returned %v after its context ended, with its take waiting for the write lock", took)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var state, attempt int
	if err := db.QueryRow(`SELECT state, attempt FROM `+defaultTable).Scan(&state, &attempt); err != nil {
		t.Fatal(err)
	}
	if state != stateWaiting || attempt != 0 {
		t.Fatalf("the message is in state %d, attempt %d, want waiting (0), never taken", state, attempt)
	}
}

// A take that waits in a batch of group commit as ctx ends, behind a write
// of the program that calls a Go function that does not return, does not
// run, and Consume returns at once. The write of the program commits once
// the function returns, and the message was never taken.
func TestStopLeavesTakeInBatch(t *testing.T) {
	db, b := blockingDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "m")
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS counts (n INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin() // holds the write lock
	if err != nil {
		t.Fatal(err)
	}
	wrote := make(chan error, 1)
	go func() {
		_, err := db.Exec(`INSERT INTO counts VALUES (ifnull(block(), 1))`)
		wrote <- err
	}()
	time.Sleep(100 * time.Millisecond) // the write of the program waits first
	r := consume(t, q, func(context.Context, *Message) error {
		t.Error("a message was handled after Consume stopped")
		return nil
	})
	time.Sleep(200 * time.Millisecond) // the take waits behind it
	committed := make(chan error, 1)
	go func() { committed <- tx.Commit() }() // runs the batch
	recv(t, b.in, "the write of the program runs")
	start := time.Now()
	if err := r.stop(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("Consume returned %v after its context ended, with its take waiting behind a Go function", took)
	}
	close(b.release)
	if err := recv(t, wrote, "the write of the program returns"); err != nil {
		t.Fatalf("the write of the program: %v", err)
	}
	if err := recv(t, committed, "the transaction commits"); err != nil {
		t.Fatal(err)
	}
	var state, attempt int
	if err := db.QueryRow(`SELECT state, attempt FROM `+defaultTable).Scan(&state, &attempt); err != nil {
		t.Fatal(err)
	}
	if state != stateWaiting || attempt != 0 {
		t.Fatalf("the message is in state %d, attempt %d, want waiting (0), never taken", state, attempt)
	}
}

// With every connection of the pool taken, a write of Consume waits for
// one up to the busy timeout and fails then, as when the database fails:
// Consume gives up once that lasted giveUp, and returns the error. It does
// not wait for ever, although nothing interrupts a statement of the queue
// once it runs.
func TestWriteWaitsForConnection(t *testing.T) {
	db := openDB(t, "_pragma=busy_timeout(200)")
	q := newQueue(t, db, "jobs")
	db.SetMaxOpenConns(2)
	publish(t, q, "x")
	started, ret := make(chan struct{}), make(chan struct{})
	r := consume(t, q, func(context.Context, *Message) error {
		close(started)
		<-ret
		return nil
	}, Workers(1), timed(func(t *timing) { t.giveUp = time.Second }))
	recv(t, started, "the handler runs")
	for range 2 {
		c, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	close(ret) // its result waits for a connection
	err := r.wait(t, 10*time.Second)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Consume returned %v, want the error of a wait for a connection that ended", err)
	}
}

// Once ctx ended, Consume does not wait for a connection to look for
// messages either.
func TestConsumeEndsLooking(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	db.SetMaxOpenConns(1)
	r := consume(t, q, func(context.Context, *Message) error { return nil },
		timed(func(t *timing) { t.poll = 50 * time.Millisecond }))
	time.Sleep(100 * time.Millisecond) // Consume started and looks each poll
	tx, err := db.Begin()              // holds the one connection
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	time.Sleep(200 * time.Millisecond) // Consume waits for the connection
	start := time.Now()
	if err := r.stop(t, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("Consume returned %v after its context ended", took)
	}
}

// A handler that returns while Consume waits for a connection to see
// whether the database was closed does not count as stuck, also when its
// MaxRun has passed meanwhile.
func TestStuckAfterPing(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	db.SetMaxOpenConns(1)
	publish(t, q, "x")
	held, ret, free := make(chan struct{}), make(chan struct{}), make(chan struct{})
	r := consume(t, q, func(ctx context.Context, m *Message) error {
		conn, err := db.Conn(context.Background()) // the one connection
		if err != nil {
			return err
		}
		go func() {
			<-free
			conn.Close()
		}()
		close(held)
		<-ret
		return nil
	}, Workers(1), MaxRun(180*time.Millisecond), timed(func(t *timing) {
		t.stuck, t.poll, t.lease, t.renew = 20*time.Millisecond, 300*time.Millisecond, 2*time.Hour, time.Hour
	}))
	recv(t, held, "the handler holds the connection")
	eventually(t, time.Second, "Consume waits for the connection", func() bool { return db.Stats().WaitCount > 0 })
	close(ret)
	time.Sleep(240 * time.Millisecond) // past MaxRun and stuck
	close(free)
	eventually(t, 5*time.Second, "the message is handled, or Consume returns", func() bool {
		select {
		case <-r.ended:
			return true
		default:
			return count(t, db, `SELECT count(*) FROM `+defaultTable) == 0
		}
	})
	if err := r.stop(t, 5*time.Second); err != nil {
		t.Fatalf("Consume returned %v with its handler returned", err)
	}
}

// When the database is closed while each worker is busy, Consume returns
// within a poll and cancels the handlers: also when each handler ran past
// MaxRun, so that there is no hold to renew.
func TestConsumeClosedBusy(t *testing.T) {
	for _, stuck := range []bool{false, true} {
		t.Run(fmt.Sprintf("past MaxRun %v", stuck), func(t *testing.T) {
			db := openDB(t)
			q := newQueue(t, db, "jobs")
			publish(t, q, "x")
			release := make(chan struct{})
			defer close(release)
			cancelled := make(chan error, 1)
			opts := []ConsumeOption{Workers(1)}
			if stuck {
				opts = append(opts, MaxRun(50*time.Millisecond), timed(func(t *timing) { t.stuck = time.Hour }))
			}
			r := consume(t, q, func(ctx context.Context, m *Message) error {
				if !stuck {
					<-ctx.Done()
					cancelled <- context.Cause(ctx)
				}
				<-release
				return nil
			}, opts...)
			eventually(t, 5*time.Second, "the message is taken", func() bool {
				return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = 1`) == 1
			})
			time.Sleep(100 * time.Millisecond) // past MaxRun
			start := time.Now()
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			err := r.wait(t, 5*time.Second)
			if took := time.Since(start); err == nil || !strings.Contains(err.Error(), "database is closed") || took > 1500*time.Millisecond {
				t.Fatalf("Consume when the database is closed: %v after %v, want it within a poll", err, took)
			}
			if !stuck {
				if cause := recv(t, cancelled, "the handler is cancelled"); !errors.Is(cause, errClosed) {
					t.Fatalf("the handler was cancelled by %v", cause)
				}
			}
		})
	}
}

// A result that cannot be written for giveUp is given up: the hold of its
// message is no longer renewed, so that the message is taken again once the
// hold ends, the take counted, and its worker is free. Holds that are
// renewed in the meantime do not hide the failure.
func TestResultNotWritten(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	if _, err := db.Exec(`CREATE TRIGGER fail BEFORE DELETE ON ` + defaultTable + ` BEGIN SELECT RAISE(ABORT, 'disk is full'); END`); err != nil {
		t.Fatal(err)
	}
	publish(t, q, "x")
	type call struct {
		attempt int
		at      time.Time
	}
	calls := make(chan call, 8)
	r := consume(t, q, func(ctx context.Context, m *Message) error {
		calls <- call{m.Attempt, time.Now()}
		return nil
	}, Workers(2), timed(func(t *timing) {
		t.lease, t.renew = 300*time.Millisecond, 50*time.Millisecond
		t.giveUp, t.shutdown = 500*time.Millisecond, 100*time.Millisecond
		t.retryWait = [2]time.Duration{10 * time.Millisecond, 50 * time.Millisecond}
	}))
	first := recv(t, calls, "the first attempt")
	second := recv(t, calls, "the second attempt")
	if d := second.at.Sub(first.at); second.attempt != 2 || d < 500*time.Millisecond || d > 1500*time.Millisecond {
		t.Fatalf("attempt %d %v after the first, want attempt 2 once the result was given up and the hold ended", second.attempt, d)
	}
	select {
	case <-r.ended:
		t.Fatalf("Consume returned %v", r.err)
	default:
	}
}

// A handler that calls runtime.Goexit, as t.Fatal does, fails as one that
// panics: the row keeps where it stopped, and its worker is free again.
func TestConsumeGoexit(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "x")
	attempts := make(chan int, 2)
	consume(t, q, func(ctx context.Context, m *Message) error {
		attempts <- m.Attempt
		if m.Attempt == 1 {
			runtime.Goexit()
		}
		return nil
	}, Workers(1), timed(func(t *timing) { t.backoff = func(int) time.Duration { return 300 * time.Millisecond } }))
	if a := recv(t, attempts, "the first attempt"); a != 1 {
		t.Fatalf("attempt %d, want 1", a)
	}
	eventually(t, 5*time.Second, "the failure is written", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = 0 AND attempt = 1`) == 1
	})
	if e := rowsOf(t, db, defaultTable, "1")[0].err.String; !strings.HasPrefix(e, "queue: the handler called runtime.Goexit\n\n") || !strings.Contains(e, "TestConsumeGoexit") {
		t.Fatalf("the error: %q, want runtime.Goexit and the stack", e)
	}
	if a := recv(t, attempts, "the second attempt"); a != 2 {
		t.Fatalf("attempt %d, want 2", a)
	}
	eventually(t, 5*time.Second, "the table is empty", func() bool { return count(t, db, `SELECT count(*) FROM `+defaultTable) == 0 })
}

// A MaxRun as long as a Duration goes does not make a worker that is busy
// count as stuck.
func TestMaxRunLongest(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "x")
	handled := make(chan struct{}, 1)
	r := consume(t, q, func(ctx context.Context, m *Message) error {
		time.Sleep(300 * time.Millisecond)
		handled <- struct{}{}
		return nil
	}, Workers(1), MaxRun(math.MaxInt64))
	recv(t, handled, "the message is handled")
	select {
	case <-r.ended:
		t.Fatalf("Consume returned %v with its one worker busy", r.err)
	case <-time.After(100 * time.Millisecond):
	}
}
