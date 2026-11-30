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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liustack/sqlite/internal/vfs"
)

// The tests of this file push the queue to the extreme cases its docs
// give: a large backlog, large messages, many rows to clean up, many
// subscriptions, a subscription nobody handles, a handler that always
// fails, a disk that is full. They run small by default. With
// QUEUE_STRESS set they run at the sizes of the docs, a million messages
// and more, which takes minutes:
//
//	QUEUE_STRESS=1 go test -run 'Test(Backlog|ConsumerMemory|CleanupKeepsUp|FileStopsGrowing|KeysSteady|ManySubscriptions|StoppedSubscription|DeadCapped|CrashingHandler)' -timeout 1h ./queue
//
// The tests that mostly wait, and set no hook of the package, run in
// parallel with each other, after the others: those that time a call or
// measure memory run alone.

// stress says whether QUEUE_STRESS is set.
func stress() bool { return os.Getenv("QUEUE_STRESS") != "" }

// sized is short, or long with QUEUE_STRESS.
func sized(short, long int) int {
	if stress() {
		return long
	}
	return short
}

// backlog adds n messages of size random bytes to subscription sub of
// queue, waiting, as Publish leaves them.
func backlog(t *testing.T, db *sql.DB, queue, sub string, n, size int) {
	t.Helper()
	now := ms(time.Now())
	each := max(1, min(10_000, (64<<20)/size))
	for n > 0 {
		k := min(n, each)
		_, err := db.Exec(`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < ?4)
			INSERT INTO `+defaultTable+` (queue, sub, state, run_at, body, published_at)
			SELECT ?1, ?2, 0, ?3, randomblob(?5), ?3 FROM c`, queue, sub, now, k, size)
		if err != nil {
			t.Fatal(err)
		}
		n -= k
	}
	checkpoint(t, db)
}

// checkpoint copies the WAL into the database and starts it over, so that
// the checkpoint of a large write does not fall into what a test times.
func checkpoint(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
}

// look is count for a goroutine other than the test's: it reports an
// error with t.Error, and gives -1.
func look(t *testing.T, db *sql.DB, query string) int {
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Errorf("%s: %v", query, err)
		return -1
	}
	return n
}

// pages is how many pages the database has.
func pages(t *testing.T, db *sql.DB) int {
	t.Helper()
	return count(t, db, `PRAGMA page_count`)
}

// liveHeap is the bytes of the Go heap in use after a collection: where
// the bodies of the messages a process holds are.
func liveHeap() int64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// timings is how long each of some calls took.
type timings []time.Duration

// at is the p-th quantile, p from 0 to 1.
func (d timings) at(p float64) time.Duration {
	s := slices.Clone(d)
	slices.Sort(s)
	return s[int(p*float64(len(s)-1))]
}

// timePublish publishes n messages one after the other, and gives how long
// each took.
func timePublish(t *testing.T, q *Queue, n int, body []byte, opts ...PublishOption) timings {
	t.Helper()
	d := make(timings, 0, n)
	for range n {
		start := time.Now()
		if err := q.Publish(t.Context(), body, opts...); err != nil {
			t.Fatal(err)
		}
		d = append(d, time.Since(start))
	}
	return d
}

// timeTakes runs a Consume of one worker and gives how long it takes for
// each message, over n messages after a few that warm it up.
func timeTakes(t *testing.T, q *Queue, n int) time.Duration {
	t.Helper()
	handled := make(chan struct{}, n+50)
	r := consume(t, q, func(context.Context, *Message) error {
		handled <- struct{}{}
		return nil
	}, Workers(1))
	for range 50 {
		recv(t, handled, "a message is handled")
	}
	start := time.Now()
	for range n {
		recv(t, handled, "a message is handled")
	}
	took := time.Since(start) / time.Duration(n)
	if err := r.stop(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	return took
}

// A backlog makes neither Publish nor a take slower, and takes no memory
// of the process: both go by the index, and Consume holds only what its
// workers handle. 100,000 messages wait, a million with QUEUE_STRESS.
func TestBacklog(t *testing.T) {
	n := sized(100_000, 1_000_000)
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	body := make([]byte, 100)
	emptyPub := timePublish(t, q, 300, body).at(0.5)
	emptyTake := timeTakes(t, q, 200)
	heap0 := liveHeap()

	backlog(t, db, "jobs", "", n, 100)
	fullPub := timePublish(t, q, 300, body).at(0.5)
	fullTake := timeTakes(t, q, 200)
	heap1 := liveHeap()
	t.Logf("empty: Publish %v, a take and its result %v. %d waiting: %v, %v. Go heap %+d KiB",
		emptyPub, emptyTake, n, fullPub, fullTake, (heap1-heap0)>>10)
	if fullPub > 3*emptyPub+2*time.Millisecond || fullTake > 3*emptyTake+2*time.Millisecond {
		t.Errorf("with %d messages waiting Publish takes %v and a take %v, want about the %v and %v of an empty queue", n, fullPub, fullTake, emptyPub, emptyTake)
	}
	if heap1-heap0 > 8<<20 {
		t.Errorf("the Go heap grew by %d KiB with %d messages waiting", (heap1-heap0)>>10, n)
	}
}

// Consume holds at most Workers messages, so a backlog of the largest
// messages takes no more memory than Workers of them: 100 messages of
// 1 MiB wait, 2,000 with QUEUE_STRESS.
func TestConsumerMemory(t *testing.T) {
	n := sized(100, 2000)
	const workers = 4
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	backlog(t, db, "jobs", "", n, maxBody)
	base := liveHeap()

	var peak, held atomic.Int64
	stop, sampled := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			if h := liveHeap() - base; h > peak.Load() {
				peak.Store(h)
			}
			if h := int64(look(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = 1`)); h > held.Load() {
				held.Store(h)
			}
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	var handled atomic.Int64
	done := make(chan struct{})
	r := consume(t, q, func(ctx context.Context, m *Message) error {
		if len(m.Body) != maxBody {
			return NoRetry(fmt.Errorf("a body of %d bytes", len(m.Body)))
		}
		time.Sleep(2 * time.Millisecond)
		if handled.Add(1) == int64(n) {
			close(done)
		}
		return nil
	}, Workers(workers))
	select {
	case <-done:
	case <-time.After(5 * time.Minute):
		t.Fatalf("%d of %d handled", handled.Load(), n)
	}
	close(stop)
	<-sampled
	if err := r.stop(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d messages of 1 MiB: at most %d held, the Go heap at most %d KiB over before", n, held.Load(), peak.Load()>>10)
	if held.Load() > workers {
		t.Errorf("%d messages held at once, want at most Workers (%d)", held.Load(), workers)
	}
	if limit := int64(4*workers*maxBody + 8<<20); peak.Load() > limit {
		t.Errorf("the Go heap grew by %d KiB, want at most %d KiB for %d workers", peak.Load()>>10, limit>>10, workers)
	}
}

// Cleanup keeps up with the messages handled with a key: 100,000 rows
// whose keys are no longer kept (a million with QUEUE_STRESS) are deleted
// a batch at a time, while Publish waits no longer than for a batch.
func TestCleanupKeepsUp(t *testing.T) {
	n := sized(100_000, 1_000_000)
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	now := ms(time.Now())
	for left := n; left > 0; left -= 10_000 {
		_, err := db.Exec(`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < ?3)
			INSERT INTO `+defaultTable+` (queue, sub, state, run_at, body, published_at, dedup_key)
			SELECT 'jobs', '', 2, ?1, x'', ?1, 'k' || (?2 + i) FROM c`, now-1, n-left, min(left, 10_000))
		if err != nil {
			t.Fatal(err)
		}
	}
	checkpoint(t, db)
	body := make([]byte, 100)
	before := timePublish(t, q, 300, body, Dedup("before"))

	q.cl.wait()
	cleaned := make(chan error, 1)
	start := time.Now()
	go func() { cleaned <- q.clean(context.Background()) }()
	var during timings
	var took time.Duration
	for took == 0 {
		select {
		case err := <-cleaned:
			if err != nil {
				t.Fatal(err)
			}
			took = time.Since(start)
		default:
			p := time.Now()
			if err := q.Publish(t.Context(), body, Dedup(fmt.Sprint("during", len(during)))); err != nil {
				t.Fatal(err)
			}
			during = append(during, time.Since(p))
		}
	}
	if left := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state = 2`); left != 0 {
		t.Fatalf("%d rows kept for keys left after a round", left)
	}
	rate := float64(n) / took.Seconds()
	t.Logf("%d rows deleted in %v, %.0f a second. Publish before: %v median, %v at 99%%. During: %d, %v, %v, %v at most",
		n, took, rate, before.at(0.5), before.at(0.99), len(during), during.at(0.5), during.at(0.99), during.at(1))
	// A queue that handles messages as fast as Consume can makes a few
	// tens of thousands of rows a second at most: cleanup goes faster.
	if rate < 10_000 {
		t.Errorf("cleanup deleted %.0f rows a second, want more than 10,000", rate)
	}
	if during.at(0.99) > before.at(0.99)+100*time.Millisecond {
		t.Errorf("Publish took %v at 99%% while cleanup ran, %v before", during.at(0.99), before.at(0.99))
	}
}

// The file does not shrink when messages are deleted, and the pages they
// leave are used again: after a burst of 10,000 messages is handled (a
// million with QUEUE_STRESS), the next burst leaves the file as large as
// the first one did.
func TestFileStopsGrowing(t *testing.T) {
	t.Parallel()
	n := sized(10_000, 1_000_000)
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	body := make([]byte, 100)
	burst := func() int {
		for left := n; left > 0; left -= 1000 {
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			for range min(left, 1000) {
				if err := q.PublishTx(t.Context(), tx, body); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		var handled atomic.Int64
		done := make(chan struct{})
		r := consume(t, q, func(context.Context, *Message) error {
			if handled.Add(1) == int64(n) {
				close(done)
			}
			return nil
		}, Workers(64))
		select {
		case <-done:
		case <-time.After(10 * time.Minute):
			t.Fatalf("%d of %d handled", handled.Load(), n)
		}
		if err := r.stop(t, 10*time.Second); err != nil {
			t.Fatal(err)
		}
		if left := count(t, db, `SELECT count(*) FROM `+defaultTable); left != 0 {
			t.Fatalf("%d rows left", left)
		}
		checkpoint(t, db)
		return pages(t, db)
	}
	first := burst()
	second := burst()
	third := burst()
	t.Logf("pages after each burst of %d: %d, %d, %d", n, first, second, third)
	if second > first+first/50+8 || third > first+first/50+8 {
		t.Errorf("the file grew from %d pages to %d and %d, want the pages used again", first, second, third)
	}
}

// sample runs f every 20ms until the test stops it.
func sample(f func()) (stop func()) {
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			f()
			select {
			case <-quit:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	return func() {
		close(quit)
		<-done
	}
}

// point is what a test of a steady state saw at a time: how many messages
// came by then (published, or for one test died), and how many rows of
// its kind there were.
type point struct {
	at   time.Time
	came int64
	rows int
}

// steady checks, at each point after warm, that the rows are no more than
// the messages that came within window before it, plus slack: the rows
// stay at what that window brings, however long the test runs.
func steady(t *testing.T, what string, points []point, warm time.Time, window time.Duration, slack int) {
	t.Helper()
	checked := 0
	for i, p := range points {
		if p.at.Before(warm) {
			continue
		}
		// The count at the start of the window: the one of the last point
		// before it, at most the count then: what came in the window counts.
		from := int64(0)
		for _, e := range points[:i] {
			if e.at.Before(p.at.Add(-window)) {
				from = e.came
			}
		}
		if limit := int(p.came-from) + slack; p.rows > limit {
			t.Errorf("%v in: %d %s, want at most %d, what came in the last %v and %d", p.at.Sub(points[0].at), p.rows, what, limit, window, slack)
			return
		}
		checked++
	}
	if checked < 10 {
		t.Fatalf("%d points checked", checked)
	}
	last := points[len(points)-1]
	t.Logf("%d came in %v, %d %s at the end", last.came, last.at.Sub(points[0].at), last.rows, what)
}

// publishFor publishes from one goroutine, a message each every, until the
// test stops it, giving the count so far.
func publishFor(t *testing.T, q *Queue, every time.Duration, opts func(i int64) []PublishOption) (published *atomic.Int64, stop func()) {
	published = new(atomic.Int64)
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(every)
		defer tick.Stop()
		for i := int64(0); ; i++ {
			select {
			case <-quit:
				return
			case <-tick.C:
			}
			if err := q.Publish(context.Background(), []byte("m"), opts(i)...); err != nil {
				t.Error(err)
				return
			}
			published.Add(1)
		}
	}()
	return published, func() {
		close(quit)
		<-done
	}
}

// The rows kept for the keys of messages handled stay at about what
// keepKey brings: 24 hours of messages, here made 150 milliseconds. Each
// message has a key of its own and is handled at once.
func TestKeysSteady(t *testing.T) {
	t.Parallel()
	run := time.Duration(sized(1000, 20_000)) * time.Millisecond
	keep, every := 150*time.Millisecond, 25*time.Millisecond
	db := openDB(t)
	q := newQueue(t, db, "jobs", limited(func(l *limits) { l.keepKey, l.every = keep, every }))
	consume(t, q, func(context.Context, *Message) error { return nil }, Workers(4))
	published, stopPub := publishFor(t, q, 2*time.Millisecond, func(i int64) []PublishOption { return []PublishOption{Dedup(fmt.Sprint(i))} })
	var mu sync.Mutex
	var points []point
	stopSample := sample(func() {
		p := point{at: time.Now(), came: published.Load()}
		p.rows = look(t, db, `SELECT count(*) FROM `+defaultTable)
		mu.Lock()
		points = append(points, p)
		mu.Unlock()
	})
	time.Sleep(run)
	stopPub()
	stopSample()
	// A key goes once keepKey passed and then a round of cleanup, which
	// starts each every and may wait a little for the write lock.
	steady(t, "rows", points, points[0].at.Add(keep+2*every), keep+6*every, 50)
}

// A queue of 64 subscriptions keeps a copy of each message for each: the
// file grows by 64 bodies for a message. Publish is still one statement,
// and its time grows with the 64 rows it writes, not with the commit.
func TestManySubscriptions(t *testing.T) {
	n := sized(200, 2000)
	db := openDB(t)
	var names []string
	for i := range maxSubscriptions {
		names = append(names, fmt.Sprintf("s%02d", i))
	}
	one := newQueue(t, db, "one")
	many := newQueue(t, db, "many", Subscriptions(names...))
	body := make([]byte, 1024)
	checkpoint(t, db)
	p0 := pages(t, db)
	oneTook := timePublish(t, one, n, body)
	checkpoint(t, db)
	p1 := pages(t, db)
	manyTook := timePublish(t, many, n, body)
	checkpoint(t, db)
	p2 := pages(t, db)
	t.Logf("%d messages of 1 KiB. One subscription: Publish %v median, %v at 99%%, %d pages. 64: %v, %v, %d pages",
		n, oneTook.at(0.5), oneTook.at(0.99), p1-p0, manyTook.at(0.5), manyTook.at(0.99), p2-p1)
	if rows := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE queue = 'many' AND length(body) = 1024`); rows != 64*n {
		t.Fatalf("%d rows of the messages, want 64 for each of %d", rows, n)
	}
	if grew := float64(p2-p1) / float64(p1-p0); grew < 40 || grew > 80 {
		t.Errorf("64 subscriptions took %.1f times the pages of one, want about 64", grew)
	}
	if manyTook.at(0.5) > 4*oneTook.at(0.5)+10*time.Millisecond {
		t.Errorf("Publish to 64 subscriptions took %v, to one %v", manyTook.at(0.5), oneTook.at(0.5))
	}
}

// A subscription that nobody handles does not make the table grow without
// end: its messages are dead once they waited for stale, and the dead go
// after deadFor. Here 7 days are 100 milliseconds and 30 days 300, and
// the test runs for 1.5 seconds, 105 of those days (20 seconds with
// QUEUE_STRESS). The rows of the subscription stay at what stale and
// deadFor bring, and the file stops growing.
func TestStoppedSubscription(t *testing.T) {
	t.Parallel()
	run := time.Duration(sized(1500, 20_000)) * time.Millisecond
	stale, deadFor, every := 100*time.Millisecond, 300*time.Millisecond, 25*time.Millisecond
	db := openDB(t)
	q := newQueue(t, db, "jobs", Subscriptions("live", "stopped"), limited(func(l *limits) {
		l.stale, l.deadFor, l.every = stale, deadFor, every
	}))
	consume(t, q, func(context.Context, *Message) error { return nil }, Sub("live"))
	published, stopPub := publishFor(t, q, 2*time.Millisecond, func(int64) []PublishOption { return nil })
	var mu sync.Mutex
	var points []point
	var sizes []int
	stopSample := sample(func() {
		p := point{at: time.Now(), came: published.Load()}
		p.rows = look(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE sub = 'stopped'`)
		size := look(t, db, `PRAGMA page_count`)
		mu.Lock()
		points = append(points, p)
		sizes = append(sizes, size)
		mu.Unlock()
	})
	time.Sleep(run)
	stopPub()
	stopSample()
	warm := points[0].at.Add(stale + deadFor + 2*every)
	steady(t, "rows of the stopped subscription", points, warm, stale+deadFor+6*every, 50)
	// The pages at the end of the warm up, and the most after.
	var atWarm, most int
	for i, p := range points {
		if p.at.Before(warm.Add(stale + deadFor)) {
			atWarm = sizes[i]
		} else {
			most = max(most, sizes[i])
		}
	}
	t.Logf("pages: %d once warm, %d at most after", atWarm, most)
	if most > atWarm+atWarm/5+16 {
		t.Errorf("the file grew from %d pages to %d", atWarm, most)
	}
}

// A handler that always fails, while messages keep coming, leaves at most
// maxDead dead messages, and those that died since the last round of
// cleanup: 200 here, with a round each 25ms, and the 10,000 of the docs
// with QUEUE_STRESS.
func TestDeadCapped(t *testing.T) {
	t.Parallel()
	maxDead, every := 200, 25*time.Millisecond
	if stress() {
		maxDead = defaultLimits().maxDead
	}
	n := 4 * maxDead
	// The messages come over 20 rounds.
	pause := 20 * every / time.Duration(n/10)
	db := openDB(t)
	q := newQueue(t, db, "jobs", limited(func(l *limits) { l.maxDead, l.every = maxDead, every }))
	consume(t, q, func(context.Context, *Message) error { return errors.New("always fails") }, MaxAttempts(1), Workers(8))
	dead := func() int { return look(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE dead_at IS NOT NULL`) }
	var mu sync.Mutex
	var points []point
	var published atomic.Int64
	// Each message dies: those that died by now are those published and
	// no longer waiting or held. The count of these is read first, so
	// that a message published in between is not taken for dead.
	stopSample := sample(func() {
		at := time.Now()
		alive := look(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state IN (0, 1)`)
		p := point{at: at, came: published.Load() - int64(alive), rows: dead()}
		mu.Lock()
		points = append(points, p)
		mu.Unlock()
	})
	for range n / 10 {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for range 10 {
			if err := q.PublishTx(t.Context(), tx, []byte("m")); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		published.Add(10)
		time.Sleep(pause)
	}
	eventually(t, time.Minute, "every message is dead or dropped", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state IN (0, 1)`) == 0
	})
	eventually(t, 10*time.Second, fmt.Sprintf("%d dead messages are left", maxDead), func() bool { return dead() == maxDead })
	stopSample()
	// Those that died since the last round, which may wait a little for
	// the write lock, are over maxDead.
	for i := range points {
		points[i].rows -= maxDead
	}
	steady(t, "dead messages over maxDead", points, points[0].at, 6*every, 10)
}

// When the disk is full, Consume tries again and returns the error once it
// failed for giveUp. A Consume started once there is room again handles
// the messages.
func TestConsumeDiskFull(t *testing.T) {
	// The VFS knows a file by the name it was opened with, links followed.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "q.db")
	db := openPath(t, path)
	q := newQueue(t, db, "jobs")
	publish(t, q, "x")
	var full atomic.Bool
	full.Store(true)
	vfs.SetFault(func(p string, op vfs.Op) int {
		if full.Load() && op == vfs.OpWrite && strings.HasPrefix(p, path) {
			return vfs.Full
		}
		return vfs.OK
	})
	t.Cleanup(func() { vfs.SetFault(nil) })
	short := timed(func(t *timing) {
		t.giveUp = 500 * time.Millisecond
		t.retryWait = [2]time.Duration{10 * time.Millisecond, 50 * time.Millisecond}
	})
	handled := make(chan string, 1)
	h := func(ctx context.Context, m *Message) error {
		handled <- string(m.Body)
		return nil
	}
	start := time.Now()
	err = consume(t, q, h, short).wait(t, 5*time.Second)
	if took := time.Since(start); err == nil || !strings.Contains(err.Error(), "full") || took < 500*time.Millisecond || took > 2*time.Second {
		t.Fatalf("Consume with the disk full: %v after %v, want the error after 500ms", err, took)
	}
	select {
	case b := <-handled:
		t.Fatalf("%s handled with the disk full", b)
	default:
	}
	full.Store(false)
	consume(t, q, h, short)
	if b := recv(t, handled, "the message is handled once there is room"); b != "x" {
		t.Fatalf("handled %q", b)
	}
	eventually(t, 5*time.Second, "the message is gone", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable) == 0
	})
	var ok string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
		t.Fatalf("integrity_check: %q, %v", ok, err)
	}
}
