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
	"slices"
	"sync"
	"testing"
	"time"
)

// renewals records the renewals of the holds of a test: when each try
// started, by renewHook, and when each renewal that wrote ran, by a trigger
// on the table of messages.
type renewals struct {
	db    *sql.DB
	lease time.Duration
	mu    sync.Mutex
	tries []time.Time
}

// watchRenewals records the renewals of the holds of db, whose holds last
// lease. refuse, when not nil, gives the error of each try, numbered from 1.
func watchRenewals(t *testing.T, db *sql.DB, lease time.Duration, refuse func(try int) error) *renewals {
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
	r := &renewals{db: db, lease: lease}
	f := func() error {
		r.mu.Lock()
		r.tries = append(r.tries, time.Now())
		n := len(r.tries)
		r.mu.Unlock()
		if refuse != nil {
			return refuse(n)
		}
		return nil
	}
	renewHook.Store(&f)
	t.Cleanup(func() { renewHook.Store(nil) })
	return r
}

// started gives when each try started, in order.
func (r *renewals) started() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Time(nil), r.tries...)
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

// writers gives when each try that wrote started: for each renewal that
// wrote, the last try that started before it ran. SQLite rounds its clock
// to the millisecond, so a try counts up to 1ms after.
func (r *renewals) writers(t *testing.T) []time.Time {
	t.Helper()
	tries := r.started()
	var out []time.Time
	for _, w := range r.wrote(t) {
		var last time.Time
		for _, s := range tries {
			if !s.After(w.Add(time.Millisecond)) {
				last = s
			}
		}
		if last.IsZero() {
			t.Fatalf("a renewal wrote at %v, before any try started", w)
		}
		out = append(out, last)
	}
	return out
}

// A write transaction of the program that holds the write lock past
// busy_timeout makes a renewal fail. The renewal is tried again at once, as
// it waited for the lock already, and holds the messages again once the
// transaction commits, before watchHold would cancel their handlers: none is
// cancelled. The renewal that failed wrote nothing, and the next comes a
// renewal after the one that wrote, so the failure costs no write. A
// transaction longer than the hold still has the handlers cancelled, before
// the hold ends. Timings scaled: holds of 3s renewed each second, and
// busy_timeout 300ms.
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
			db := openDB(t, "_pragma=busy_timeout(300)")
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
			consume(t, q, func(ctx context.Context, m *Message) error {
				started <- struct{}{}
				select {
				case <-ctx.Done():
				case <-release:
				}
				ends <- end{context.Cause(ctx), time.Now()}
				return nil
			}, Workers(3), timed(func(t *timing) { t.lease, t.renew = lease, renew }))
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
					if d := e.at.Sub(began); d >= lease {
						t.Fatalf("a handler was cancelled %v after the transaction began, once the hold had ended", d)
					}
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
			tries, writers := rw.started(), rw.writers(t)
			failed := 0
			for _, s := range tries {
				if s.After(began) && s.Before(began.Add(tc.hold)) && !slices.ContainsFunc(writers, s.Equal) {
					failed++
				}
			}
			if failed == 0 {
				t.Fatal("no renewal failed while the transaction held the write lock")
			}
			for i := 1; i < len(writers); i++ {
				if d := writers[i].Sub(writers[i-1]); d < renew-2*time.Millisecond {
					t.Fatalf("two renewals that wrote started %v apart, less than a renewal (%v): tries %v, writers %v", d, renew, tries, writers)
				}
			}
			t.Logf("transaction of %v: %d tries failed, %d renewals wrote in %d tries", tc.hold, failed, len(writers), len(tries))
		})
	}
}

// A renewal that fails at once, as on a full disk, is tried again soon and
// then less and less often: retryWait[0] after the try before it started,
// then twice as long each time. The last try comes retryWait[0] before
// watchHold cancels the handler, not after.
func TestRenewRetryPace(t *testing.T) {
	const lease, renew, first = 3 * time.Second, time.Second, 100 * time.Millisecond
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	rw := watchRenewals(t, db, lease, func(int) error { return errors.New("renewal refused") })
	publish(t, q, "m")
	b := newBlocking()
	consume(t, q, b.h, Workers(1), timed(func(t *timing) {
		t.lease, t.renew, t.retryWait = lease, renew, [2]time.Duration{first, 5 * time.Second}
	}))
	recv(t, b.started, "the handler runs")
	runAt := time.UnixMilli(int64(count(t, db, `SELECT run_at FROM `+defaultTable+` WHERE state = 1`)))
	if c := recv(t, b.cause, "the handler ends"); !errors.Is(c, errHoldNotRenewed) {
		t.Fatalf("the context of the handler ended with %v, want %v", c, errHoldNotRenewed)
	}
	cancelled := time.Now()
	var tries []time.Time
	for _, s := range rw.started() {
		if s.Before(cancelled) {
			tries = append(tries, s)
		}
	}
	// Tries at 1s, then 100ms, 200ms and 400ms later. The next would be
	// 800ms later, past the cancel (2s): it comes 100ms before it.
	if len(tries) != 5 {
		t.Fatalf("%d tries before the handler was cancelled, want 5: %v", len(tries), tries)
	}
	for i, want := range []time.Duration{first, 2 * first, 4 * first} {
		if d := tries[i+1].Sub(tries[i]); d < want-2*time.Millisecond || d > want+250*time.Millisecond {
			t.Fatalf("try %d came %v after the one before, want %v: %v", i+2, d, want, tries)
		}
	}
	// watchHold cancels a renewal before the hold ends, by Go's clock,
	// which read it before the take ran.
	cancel := runAt.Add(-renew)
	if last := tries[4]; last.Before(cancel.Add(-first-50*time.Millisecond)) || !last.Before(cancel) {
		t.Fatalf("the last try came %v before the cancel, want %v", cancel.Sub(last), first)
	}
	if n := len(rw.wrote(t)); n != 0 {
		t.Fatalf("%d renewals wrote, want none", n)
	}
}

// Consume returns on time while renewals fail: the wait before the next try
// ends as Consume stops, and a try that waits for the write lock waits no
// longer than busy_timeout.
func TestStopWhileRenewalsFail(t *testing.T) {
	const lease, renew = 3 * time.Second, time.Second
	t.Run("refused", func(t *testing.T) {
		db := openDB(t)
		q := newQueue(t, db, "jobs")
		rw := watchRenewals(t, db, lease, func(int) error { return errors.New("renewal refused") })
		publish(t, q, "m")
		b := newBlocking()
		// The next try would come a renewal after the first.
		r := consume(t, q, b.h, Workers(1), timed(func(t *timing) {
			t.lease, t.renew, t.shutdown, t.retryWait = lease, renew, 0, [2]time.Duration{renew, 5 * time.Second}
		}))
		recv(t, b.started, "the handler runs")
		eventually(t, 5*time.Second, "a try fails", func() bool { return len(rw.started()) > 0 })
		stopped := time.Now()
		if err := r.stop(t, 5*time.Second); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(stopped); d > 500*time.Millisecond {
			t.Fatalf("Consume returned %v after its context ended", d)
		}
	})
	t.Run("locked", func(t *testing.T) {
		const busy, cancelled = 300 * time.Millisecond, 500 * time.Millisecond
		db := openDB(t, "_pragma=busy_timeout(300)")
		q := newQueue(t, db, "jobs")
		rw := watchRenewals(t, db, lease, nil)
		publish(t, q, "m")
		b := newBlocking()
		r := consume(t, q, b.h, Workers(1), timed(func(t *timing) {
			t.lease, t.renew, t.shutdown, t.cancelled = lease, renew, 0, cancelled
		}))
		recv(t, b.started, "the handler runs")
		tx, err := db.Begin() // holds the write lock until Consume returned
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		// The first try fails after busy_timeout, and the next waits for the
		// lock.
		eventually(t, 5*time.Second, "a try fails", func() bool { return len(rw.started()) > 1 })
		stopped := time.Now()
		if err := r.stop(t, 5*time.Second); err != nil {
			t.Fatal(err)
		}
		// The handlers get cancelled, and their results wait for the lock
		// too.
		if d := time.Since(stopped); d > cancelled+busy+500*time.Millisecond {
			t.Fatalf("Consume returned %v after its context ended", d)
		}
	})
}
