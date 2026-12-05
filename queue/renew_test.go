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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liustack/sqlite/internal/vfs"
)

// clockSlack is how far two readings of a clock can be off from the time
// between them: a step of Go's clock, on windows the longest tick of the
// system's timer (see beat), and the millisecond SQLite rounds its clock
// to.
const clockSlack = 15625*time.Microsecond + time.Millisecond

// renewals records the renewals of the holds of a test: each try, from the
// trace of the Consume (option), and when each renewal that wrote ran, by a
// trigger on the table of messages.
type renewals struct {
	db    *sql.DB
	lease time.Duration
	mu    sync.Mutex
	tries []renewTry
}

// renewTry is a try of a renewal: when it started, from the time its pace
// counts from, when it ended, and whether it failed.
type renewTry struct {
	start, end time.Time
	failed     bool
}

// watchRenewals records the renewals of the holds of db, whose holds last
// lease. refuse, when not nil, gives the error of each try that has holds
// to renew, before it runs.
func watchRenewals(t *testing.T, db *sql.DB, lease time.Duration, refuse func() error) *renewals {
	t.Helper()
	// A renewal sets run_at and keeps the state and the token. All the
	// rows of one get the same run_at: SQLite reads the clock once for
	// each run of a statement.
	if _, err := db.Exec(`CREATE TABLE renewals (at INTEGER NOT NULL);
		CREATE TRIGGER renewals AFTER UPDATE OF run_at ON ` + defaultTable + `
		WHEN OLD.state = 1 AND NEW.state = 1 AND OLD.token = NEW.token
		BEGIN INSERT INTO renewals VALUES (NEW.run_at); END`); err != nil {
		t.Fatal(err)
	}
	if refuse != nil {
		renewHook.Store(&refuse)
		t.Cleanup(func() { renewHook.Store(nil) })
	}
	return &renewals{db: db, lease: lease}
}

// option has a Consume tell r of each try of a renewal.
func (r *renewals) option() ConsumeOption {
	return consumeFunc(func(c *consumeConfig) {
		c.trace = func(step string, start time.Time, d time.Duration) {
			if step != "renew" && step != "renew failed" {
				return
			}
			r.mu.Lock()
			r.tries = append(r.tries, renewTry{start, start.Add(d), step == "renew failed"})
			r.mu.Unlock()
		}
	})
}

// all gives the tries that ended, in order.
func (r *renewals) all() []renewTry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]renewTry(nil), r.tries...)
}

// failed gives when each try that failed started, in order.
func (r *renewals) failed() []time.Time {
	var out []time.Time
	for _, s := range r.all() {
		if s.failed {
			out = append(out, s.start)
		}
	}
	return out
}

// wrote gives when each renewal that wrote ran, by SQLite's clock, to the
// millisecond, in order.
func (r *renewals) wrote(t *testing.T) []time.Time {
	t.Helper()
	rows, err := r.db.Query(`SELECT DISTINCT at FROM renewals ORDER BY at`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []time.Time
	for rows.Next() {
		var at int64
		if err := rows.Scan(&at); err != nil {
			t.Fatal(err)
		}
		out = append(out, time.UnixMilli(at).Add(-r.lease))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// untilDone is a handler that runs until its context ends. It says when it
// starts, and why and when its context ended.
type untilDone struct {
	started chan struct{}
	ended   chan handlerEnd
}

type handlerEnd struct {
	cause error
	at    time.Time
}

// newUntilDone gives an untilDone for up to n messages.
func newUntilDone(n int) *untilDone {
	return &untilDone{started: make(chan struct{}, n), ended: make(chan handlerEnd, n)}
}

func (u *untilDone) h(ctx context.Context, m *Message) error {
	u.started <- struct{}{}
	<-ctx.Done()
	u.ended <- handlerEnd{context.Cause(ctx), time.Now()}
	return ctx.Err()
}

// A write transaction of the program that holds the write lock past
// busy_timeout makes a renewal fail. The renewal is tried again at once, as
// it waited for the lock already, and holds the messages again once the
// transaction commits, before watchHold would cancel their handlers: none is
// cancelled. A try that failed wrote nothing, and the next renewal comes a
// renewal after the try that worked, so the failure costs no write. A
// transaction longer than the hold still has the handlers cancelled, before
// the hold ends. Timings scaled: holds of 3s renewed each second, and
// busy_timeout 300ms.
// A time past its bound is explained by the disk or a stall (trials).
func TestLongWriteKeepsHolds(t *testing.T) {
	const lease, renew = 3 * time.Second, time.Second
	for _, tc := range []struct {
		hold      time.Duration
		cancelled bool
	}{
		{1400 * time.Millisecond, false},
		{3500 * time.Millisecond, true},
	} {
		t.Run(tc.hold.String(), func(t *testing.T) {
			trials(t, func(t *testing.T, tr *trial) {
				db := openDB(t, "_pragma=busy_timeout(300)")
				tr.watch(t, db)
				q := newQueue(t, db, "jobs")
				if _, err := db.Exec(`CREATE TABLE other (x)`); err != nil {
					t.Fatal(err)
				}
				rw := watchRenewals(t, db, lease, nil)
				for i := range 3 {
					publish(t, q, fmt.Sprint(i))
				}
				type end struct {
					cause error
					at    time.Time
				}
				started, ends, release := make(chan struct{}, 3), make(chan end, 3), make(chan struct{})
				r := consume(t, q, func(ctx context.Context, m *Message) error {
					started <- struct{}{}
					select {
					case <-ctx.Done():
					case <-release:
					}
					ends <- end{context.Cause(ctx), time.Now()}
					return nil
				}, Workers(3), rw.option(), timed(func(t *timing) { t.lease, t.renew = lease, renew }))
				for range 3 {
					recv(t, started, "a handler starts")
				}
				// Right after a renewal wrote, so that the next one comes while
				// the transaction holds the write lock.
				n := len(rw.wrote(t))
				eventually(t, 5*time.Second, "a renewal writes", func() bool { return len(rw.wrote(t)) > n })
				began := time.Now()
				tx, err := db.Begin() // BEGIN IMMEDIATE: holds the write lock
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec(`INSERT INTO other VALUES (1)`); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Until(began.Add(tc.hold)))
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				if tc.cancelled {
					for range 3 {
						e := recv(t, ends, "a handler is cancelled")
						if !errors.Is(e.cause, errHoldNotRenewed) {
							t.Fatalf("the context of a handler ended with %v, want %v", e.cause, errHoldNotRenewed)
						}
						// Before the hold the renewal before the transaction gave ended.
						tr.late("a handler was cancelled after the transaction began", began, e.at, 0, lease-time.Nanosecond)
					}
					close(release)
					return
				}
				// Past the end of the hold the renewal before the transaction
				// gave.
				select {
				case e := <-ends:
					t.Fatalf("the context of a handler ended %v after the transaction began, with %v", e.at.Sub(began), e.cause)
				case <-time.After(time.Until(began.Add(lease + 200*time.Millisecond))):
				}
				close(release)
				for range 3 {
					if e := recv(t, ends, "a handler returns"); e.cause != nil {
						t.Fatalf("the context of a handler ended with %v", e.cause)
					}
				}
				if err := r.stop(t, 5*time.Second); err != nil {
					t.Fatal(err)
				}
				tries, wrote := rw.all(), rw.wrote(t)
				failed := 0
				var worked []renewTry
				for _, s := range tries {
					switch {
					case !s.failed:
						worked = append(worked, s)
					case s.start.After(began) && s.start.Before(began.Add(tc.hold)):
						failed++
					}
				}
				if failed == 0 {
					t.Fatalf("no renewal failed while the transaction held the write lock: %v", tries)
				}
				// Each renewal that wrote ran in a try that worked.
				for _, w := range wrote {
					found := false
					for _, s := range worked {
						if !w.Before(s.start.Add(-clockSlack)) && !w.After(s.end.Add(clockSlack)) {
							found = true
							break
						}
					}
					if !found {
						t.Fatalf("a renewal wrote at %v, in no try that worked: %v", w, tries)
					}
				}
				for i := 1; i < len(worked); i++ {
					if d := worked[i].start.Sub(worked[i-1].start); d < renew-clockSlack {
						t.Fatalf("two tries that worked started %v apart, less than a renewal (%v): %v", d, renew, tries)
					}
				}
				t.Logf("transaction of %v: %d tries failed, %d renewals wrote, in %d tries", tc.hold, failed, len(wrote), len(tries))
			})
		})
	}
}

// A renewal that fails at once, as on a full disk, is tried again soon and
// then less and less often: retryWait[0] after the try before it started,
// then twice as long each time, up to renew. The hold is long, so that no
// handler comes near its cancel meanwhile.
// A time past its bound is explained by the disk or a stall (trials).
func TestRenewRetryPace(t *testing.T) {
	trials(t, func(t *testing.T, tr *trial) {
		const renew, first = time.Second, 100 * time.Millisecond
		db := openDB(t)
		tr.watch(t, db)
		q := newQueue(t, db, "jobs")
		rw := watchRenewals(t, db, 10*time.Second, func() error { return errors.New("renewal refused") })
		publish(t, q, "m")
		u := newUntilDone(1)
		r := consume(t, q, u.h, Workers(1), rw.option(), timed(func(t *timing) {
			t.lease, t.renew, t.shutdown, t.retryWait = 10*time.Second, renew, 0, [2]time.Duration{first, 5 * time.Second}
		}))
		recv(t, u.started, "the handler runs")
		want := []time.Duration{first, 2 * first, 4 * first, 8 * first, renew}
		eventually(t, 10*time.Second, "the tries fail", func() bool { return len(rw.failed()) > len(want) })
		if err := r.stop(t, 5*time.Second); err != nil {
			t.Fatal(err)
		}
		tries := rw.failed()
		for i, w := range want {
			if d := tries[i+1].Sub(tries[i]); d < w-clockSlack {
				t.Fatalf("try %d came %v after the one before, want %v: %v", i+2, d, w, tries)
			}
		}
		// Soon: not a renewal later, as the next renewal would have come.
		tr.late(fmt.Sprintf("the first try again (due %v after) came", first), tries[0], tries[1], 0, renew/2-time.Nanosecond)
		if n := len(rw.wrote(t)); n != 0 {
			t.Fatalf("%d renewals wrote, want none", n)
		}
	})
}

// When the next try of a renewal that fails would come only after
// watchHold cancels a handler, one more try comes before the cancel: the
// handler gets a last chance to keep its hold. Tries come at 1s, then
// 150ms, 300ms and 600ms later, at 2.05s. The next would be a renewal
// later, past the cancel at 2.7s, and comes 150ms before the cancel
// instead. The cancel is 650ms from the tries of the pace, and 700ms from
// those of a renewal each second.
// A time past its bound is explained by the disk or a stall (trials).
func TestRenewTryBeforeCancel(t *testing.T) {
	trials(t, func(t *testing.T, tr *trial) {
		const lease, renew = 3700 * time.Millisecond, time.Second
		db := openDB(t)
		tr.watch(t, db)
		q := newQueue(t, db, "jobs")
		rw := watchRenewals(t, db, lease, func() error { return errors.New("renewal refused") })
		publish(t, q, "m")
		u := newUntilDone(1)
		consume(t, q, u.h, Workers(1), rw.option(), timed(func(t *timing) {
			t.lease, t.renew, t.retryWait = lease, renew, [2]time.Duration{150 * time.Millisecond, 5 * time.Second}
		}))
		recv(t, u.started, "the handler runs")
		runAt := time.UnixMilli(int64(count(t, db, `SELECT run_at FROM `+defaultTable+` WHERE state = 1`)))
		if e := recv(t, u.ended, "the handler ends"); !errors.Is(e.cause, errHoldNotRenewed) {
			t.Fatalf("the context of the handler ended with %v, want %v", e.cause, errHoldNotRenewed)
		}
		checkTryBeforeCancel(t, tr, rw, runAt.Add(-renew))
	})
}

// Each handler gets its try before its cancel, also when another handler's
// cancel is about to come: the second message is taken 500ms after the
// first. The try 150ms before the first cancel fails, and the next would
// come a renewal later, past the second cancel: one more comes 150ms
// before it.
// A time past its bound is explained by the disk or a stall (trials).
func TestRenewTryBeforeEachCancel(t *testing.T) {
	trials(t, func(t *testing.T, tr *trial) {
		const lease, renew = 3700 * time.Millisecond, time.Second
		db := openDB(t)
		tr.watch(t, db)
		q := newQueue(t, db, "jobs")
		rw := watchRenewals(t, db, lease, func() error { return errors.New("renewal refused") })
		u := newUntilDone(2)
		consume(t, q, u.h, Workers(2), rw.option(), timed(func(t *timing) {
			t.lease, t.renew, t.retryWait = lease, renew, [2]time.Duration{150 * time.Millisecond, 5 * time.Second}
		}))
		runAt := func(body string) time.Time {
			return time.UnixMilli(int64(count(t, db, `SELECT run_at FROM `+defaultTable+` WHERE state = 1 AND body = CAST(? AS BLOB)`, body)))
		}
		publish(t, q, "a")
		recv(t, u.started, "the first handler runs")
		time.Sleep(500 * time.Millisecond)
		publish(t, q, "b")
		recv(t, u.started, "the second handler runs")
		cancels := []time.Time{runAt("a").Add(-renew), runAt("b").Add(-renew)}
		for range 2 {
			if e := recv(t, u.ended, "a handler ends"); !errors.Is(e.cause, errHoldNotRenewed) {
				t.Fatalf("the context of a handler ended with %v, want %v", e.cause, errHoldNotRenewed)
			}
		}
		for _, c := range cancels {
			checkTryBeforeCancel(t, tr, rw, c)
		}
	})
}

// checkTryBeforeCancel tells tr unless one of tries started shortly before
// cancel, when watchHold cancels a handler. cancel is read from the table:
// Go's clock read the start of the hold before the take ran, so the
// handler is cancelled a little before. The window is from 400ms before
// the cancel to 150ms after. A try that came after the window is late, as
// late says. The trace of a try comes once it ended, in the goroutine of
// the renewals, and the cancel in another: it first waits up to 5 seconds
// for a try from the window on.
func checkTryBeforeCancel(t *testing.T, tr *trial, rw *renewals, cancel time.Time) {
	t.Helper()
	from := cancel.Add(-400 * time.Millisecond)
	eventually(t, 5*time.Second, "a try from 400ms before the cancel is traced", func() bool {
		f := rw.failed()
		return len(f) > 0 && !f[len(f)-1].Before(from)
	})
	tries := rw.failed()
	var after []time.Time // in the order they came
	for _, s := range tries {
		if !s.Before(from) && s.Before(cancel.Add(150*time.Millisecond)) {
			return
		}
		if !s.Before(from) {
			after = append(after, s)
		}
	}
	var at []time.Duration
	for _, s := range tries {
		at = append(at, s.Sub(cancel).Round(time.Millisecond))
	}
	what := fmt.Sprintf("no try came shortly before the cancel: the tries came at %v from it", at)
	if len(after) == 0 {
		tr.fail("%s", what)
		return
	}
	tr.late(what+". The first from 400ms before the cancel came", from, after[0], 0, 550*time.Millisecond-time.Nanosecond)
}

// Once Consume stops, no renewal starts, also when the try that ran as it
// stopped failed after a wait longer than the pace, as one that waited
// busy_timeout for the write lock: the timer of the next try is then due as
// the stop is, and a select picks one of the two at random. A renewal then
// would hold the message of a handler whose result Consume gave up on for
// a hold more, and Consume would wait for it. Each round has both due at
// once.
func TestNoRenewalAfterStop(t *testing.T) {
	for range 30 {
		var stopped, after atomic.Bool
		in := make(chan struct{}, 1)
		f := func() error {
			if stopped.Load() {
				after.Store(true)
			}
			select {
			case in <- struct{}{}:
			default:
			}
			time.Sleep(20 * time.Millisecond) // as a wait for the write lock
			return errors.New("database is locked")
		}
		renewHook.Store(&f)
		t.Cleanup(func() { renewHook.Store(nil) })
		j := &job{m: Message{ID: 1}, token: 1, ctx: t.Context(), holdEnds: time.Now().Add(time.Hour)}
		c := &consumer{
			q:     &Queue{name: "jobs"},
			cfg:   consumeConfig{t: timing{lease: time.Hour, renew: 10 * time.Millisecond, retryWait: [2]time.Duration{5 * time.Millisecond, 50 * time.Millisecond}}},
			held:  map[holdKey]*job{j.key(): j},
			quit:  make(chan struct{}),
			notes: newNotifier(nil, errorEvery),
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.renewLoop()
		}()
		recv(t, in, "a try runs")
		stopped.Store(true)
		// As stop does, while the try waits.
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		close(c.quit)
		recv(t, done, "renewLoop returns")
		if after.Load() {
			t.Fatal("a renewal started once Consume stopped")
		}
	}
}

// Consume returns on time while renewals fail: the wait before the next try
// ends as Consume stops, and a try that waits for the write lock waits no
// longer than busy_timeout. These guard the time Consume takes to stop, and
// pass with tries only at each renewal too. Consume returns once the
// message is given back, after a commit (trials).
func TestStopWhileRenewalsFail(t *testing.T) {
	t.Run("refused", func(t *testing.T) { trials(t, stopWhileRefused(0)) })
	t.Run("locked", func(t *testing.T) { trials(t, stopWhileLocked) })
}

// stopWhileLocked is the trial of TestStopWhileRenewalsFail/locked.
func stopWhileLocked(t *testing.T, tr *trial) {
	const busy, cancelled = 300 * time.Millisecond, 500 * time.Millisecond
	db := openDB(t, "_pragma=busy_timeout(300)")
	tr.watch(t, db)
	q := newQueue(t, db, "jobs")
	rw := watchRenewals(t, db, 3*time.Second, nil)
	publish(t, q, "m")
	u := newUntilDone(1)
	r := consume(t, q, u.h, Workers(1), rw.option(), timed(func(t *timing) {
		t.lease, t.renew, t.shutdown, t.cancelled = 3*time.Second, time.Second, 0, cancelled
	}))
	recv(t, u.started, "the handler runs")
	tx, err := db.Begin() // holds the write lock until Consume returned
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// The first try fails after busy_timeout, and the next waits for the
	// lock.
	eventually(t, 5*time.Second, "a try fails", func() bool { return len(rw.failed()) > 0 })
	stopped := time.Now()
	if err := r.stop(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	// The handler is cancelled, and its result waits for the lock too.
	tr.late("Consume returned after its context ended", stopped, time.Now(), 0, cancelled+busy+time.Second)
}

// A sync of the WAL of 2.5s in the write that gives the message back as
// Consume stops makes the trial of TestStopWhileRenewalsFail/refused fail,
// and the slow sync explains it.
func TestStopWhileRenewalsFailSlowSync(t *testing.T) {
	tr := runTrial(t, stopWhileRefused(2500*time.Millisecond))
	if !tr.failed() || !tr.explained() {
		t.Fatalf("with a sync of 2.5s as Consume stops:\n%s\nwant Consume late while the disk held the database", tr)
	}
	t.Logf("%s", tr)
}

// stopWhileRefused gives a trial of TestStopWhileRenewalsFail/refused, with
// the first sync of the WAL once Consume stops sync long, when it is not
// zero.
func stopWhileRefused(sync time.Duration) func(t *testing.T, tr *trial) {
	return func(t *testing.T, tr *trial) {
		db := openDB(t)
		tr.watch(t, db)
		q := newQueue(t, db, "jobs")
		var stopping atomic.Bool
		if sync > 0 {
			var path string
			if err := db.QueryRow(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&path); err != nil {
				t.Fatal(err)
			}
			var once atomic.Bool
			vfs.SetFault(func(p string, op vfs.Op) int {
				if op == vfs.OpSync && p == path+"-wal" && stopping.Load() && once.CompareAndSwap(false, true) {
					time.Sleep(sync)
				}
				return vfs.OK
			})
			t.Cleanup(func() { vfs.SetFault(nil) })
		}
		rw := watchRenewals(t, db, 9*time.Second, func() error { return errors.New("renewal refused") })
		publish(t, q, "m")
		u := newUntilDone(1)
		// The next try would come 2s after the first.
		r := consume(t, q, u.h, Workers(1), rw.option(), timed(func(t *timing) {
			t.lease, t.renew, t.shutdown, t.retryWait = 9*time.Second, 3*time.Second, 0, [2]time.Duration{2 * time.Second, 5 * time.Second}
		}))
		recv(t, u.started, "the handler runs")
		eventually(t, 10*time.Second, "a try fails", func() bool { return len(rw.failed()) > 0 })
		stopping.Store(true)
		stopped := time.Now()
		if err := r.stop(t, 5*time.Second); err != nil {
			t.Fatal(err)
		}
		tr.late("Consume returned after its context ended", stopped, time.Now(), 0, time.Second)
	}
}
