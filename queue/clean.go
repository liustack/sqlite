// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/liustack/sqlite/internal/queuehook"
)

// dropRow, set by an UPDATE, makes a row what is left of a message no
// subscription has to handle any more: with a key, kept for it for ?3 ms
// from when the statement runs, and else deleted by the next sweep.
const dropRow = `state = 2, body = x'', error = NULL, dead_at = NULL, token = 0,
	run_at = CASE WHEN dedup_key IS NULL THEN 0 ELSE ` + nowMS + ` + ?3 END`

// cleanSQL is the statements of cleanup, on subscription ?2 of queue ?1.
// Those that change rows change up to a batch of them.
type cleanSQL struct {
	subs, stale, expired, over, drop, left, sweep string
}

func (q *Queue) cleanSQL() cleanSQL {
	t := q.table
	in := ` FROM ` + t + ` WHERE queue = ?1 AND sub = ?2`
	return cleanSQL{
		// The subscriptions with rows in the queue, each found in the index
		// after the one before it, so that the rows are not read.
		subs: `WITH RECURSIVE s(sub) AS (
				SELECT (SELECT min(sub) FROM ` + t + ` WHERE queue = ?1)
				UNION ALL
				SELECT (SELECT min(sub) FROM ` + t + ` WHERE queue = ?1 AND sub > s.sub) FROM s WHERE s.sub IS NOT NULL)
			SELECT sub FROM s WHERE sub IS NOT NULL`,
		// Makes dead at ?4, with error ?5, the messages in state ?3 (0, or
		// 1 for a hold that ended) that came due by ?6. Up to ?7.
		stale: `UPDATE ` + t + ` SET state = 3, run_at = ?4, dead_at = ?4, token = 0, error = ?5
			WHERE id IN (SELECT id` + in + ` AND state = ?3 AND run_at <= ?6 ORDER BY run_at, id LIMIT ?7)`,
		// Drops the dead messages that died by ?4. Up to ?5.
		expired: `UPDATE ` + t + ` SET ` + dropRow + `
			WHERE id IN (SELECT id` + in + ` AND dead_at <= ?4 LIMIT ?5)`,
		// Drops the dead messages past the newest ?4 of them, the oldest
		// first, by when they died and then by ID. Up to ?5. The ?4th
		// newest is found first, and those older than it are dropped: a run
		// reads up to ?4 and ?5 entries of the index, however many dead
		// messages there are, and keeps the newest ?4 that are there as it
		// runs.
		over: `UPDATE ` + t + ` SET ` + dropRow + `
			WHERE id IN (SELECT id` + in + ` AND dead_at IS NOT NULL
				AND (dead_at, id) < (SELECT dead_at, id` + in + ` AND dead_at IS NOT NULL ORDER BY dead_at DESC, id DESC LIMIT 1 OFFSET ?4 - 1)
				ORDER BY dead_at, id LIMIT ?5)`,
		// Drops the messages of the subscription, for Unsubscribe, while
		// its declaration is the one made at ?5 (NULL: while it has none).
		// Up to ?4.
		drop: `UPDATE ` + t + ` SET ` + dropRow + `
			WHERE id IN (SELECT id` + in + ` AND state IN (0, 1, 3, 4)
				AND (SELECT declared_at FROM ` + q.subs + ` WHERE queue = ?1 AND sub = ?2) IS ?5 LIMIT ?4)`,
		// Whether the subscription has messages to handle, dead or not.
		left: `SELECT EXISTS (SELECT 1` + in + ` AND state IN (0, 1, 3, 4))`,
		// Deletes the rows kept for a key until ?3 or before. Up to ?4.
		sweep: `DELETE FROM ` + t + ` WHERE id IN (SELECT id` + in + ` AND state = 2 AND run_at <= ?3 LIMIT ?4)`,
	}
}

// A cleaner starts the rounds of cleanup of a queue of a database, as the
// program opened it with sql.Open: one at a time, and at most one each
// every.
type cleaner struct {
	// next is when the next round may start, in Unix nanoseconds, but for
	// the first of a Consume: every after the last round started, and
	// after the first use of the queue. Read with no lock by each Publish.
	next atomic.Int64
	mu   sync.Mutex
	// last is when the last round started, in Unix nanoseconds, 0 before
	// the first.
	last int64
	// done is closed when the round that runs ends, nil when none runs.
	done chan struct{}
	// watchers are called after each round that works, whoever ran it:
	// the Consumes of the queue, for which a round that failed is then
	// over (watch).
	watchers map[*func()]struct{}
}

// cleanerKey is a queue of a database: table is the name of its table in
// lower case. It does not keep the database from being freed.
type cleanerKey struct {
	db           weak.Pointer[sql.DB]
	table, queue string
}

// cleaners has the cleaner of each queue of each database the program has,
// by cleanerKey. A database opened again is new to it, as in a new
// process, also when its file is new and has the inode of one deleted.
var cleaners sync.Map

// cleanerOf gives the cleaner of the queue named queue in table of db. The
// first round may start every after the first use of the queue with db.
// The cleaner goes once db is freed.
func cleanerOf(db *sql.DB, table, queue string, every time.Duration) *cleaner {
	k := cleanerKey{weak.Make(db), table, queue}
	if c, ok := cleaners.Load(k); ok {
		return c.(*cleaner)
	}
	c := &cleaner{}
	c.next.Store(time.Now().Add(every).UnixNano())
	have, loaded := cleaners.LoadOrStore(k, c)
	if !loaded {
		runtime.AddCleanup(db, func(k cleanerKey) { cleaners.Delete(k) }, k)
	}
	return have.(*cleaner)
}

// claim says whether a round may start now: none runs, none started within
// every and, unless it is the first of a Consume, the queue was first used
// before. Then it gives the channel to give end as the round ends.
func (c *cleaner) claim(every time.Duration, first bool) (chan struct{}, bool) {
	now := time.Now().UnixNano()
	if !first && now < c.next.Load() {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done != nil || c.last != 0 && now < c.last+int64(every) || !first && now < c.next.Load() {
		return nil, false
	}
	c.last = now
	c.next.Store(now + int64(every))
	c.done = make(chan struct{})
	return c.done, true
}

// end says that the round claim gave done to ended, and whether it
// worked: then it calls the watchers, with no lock held.
func (c *cleaner) end(done chan struct{}, worked bool) {
	c.mu.Lock()
	c.done = nil
	var call []func()
	if worked {
		for f := range c.watchers {
			call = append(call, *f)
		}
	}
	c.mu.Unlock()
	close(done)
	for _, f := range call {
		f()
	}
}

// watch has f called after each round of the queue that works, until the
// func it gives is called.
func (c *cleaner) watch(f func()) (unwatch func()) {
	k := &f
	c.mu.Lock()
	if c.watchers == nil {
		c.watchers = map[*func()]struct{}{}
	}
	c.watchers[k] = struct{}{}
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		delete(c.watchers, k)
		c.mu.Unlock()
	}
}

// running says whether a round runs.
func (c *cleaner) running() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.done != nil
}

// wait waits for the round that runs, if one does, to end.
func (c *cleaner) wait() {
	c.mu.Lock()
	done := c.done
	c.mu.Unlock()
	if done != nil {
		<-done
	}
}

// startClean starts a round of cleanup of the queue in a goroutine of its
// own, unless one runs, or one started within every with the database of
// q, or the queue was first used with it within every. It does not wait
// for it, and the round writes outside any transaction of the caller. A
// round that fails stops: the next one tries again. Once the program
// closes the database, the round finds it closed and stops, but a
// statement of it that runs then still ends: database/sql does not wait
// for it.
func (q *Queue) startClean() {
	done, ok := q.cl.claim(q.lim.every, false)
	if !ok {
		return
	}
	go func() {
		err := q.round(context.Background(), "publish")
		q.cl.end(done, err == nil)
	}()
}

// round runs a round of cleanup that by started, telling q.hook.
func (q *Queue) round(ctx context.Context, by string) error {
	h := q.hook
	if h != nil && h.begin != nil {
		h.begin(by)
	}
	err := q.clean(ctx)
	// Also after a round that failed: the numbers still tell how the
	// messages stand.
	if cerr := q.count(ctx); err == nil {
		err = cerr
	}
	if h != nil && h.end != nil {
		h.end(by, err)
	}
	return err
}

// count counts the messages of each subscription, as Stats does, for
// sqlite.Stats to report.
func (q *Queue) count(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, q.wait)
	defer cancel()
	at := time.Now()
	subs, err := q.Stats(ctx)
	if err != nil {
		return err
	}
	counted := make([]queuehook.Backlog, len(subs))
	for i, s := range subs {
		counted[i] = queuehook.Backlog(s)
	}
	q.reg.Count(at, counted)
	return nil
}

// clean runs a round of cleanup of the queue. On each subscription
// with rows: a message that came due and is not taken for a
// while is dead, a dead message is dropped once it is old or its
// subscription has too many, and the rows kept for a key are deleted once
// the key is no longer kept. A message dropped with a key is kept for it.
// Each statement changes up to a batch of rows, so that other writes go
// on in between.
func (q *Queue) clean(ctx context.Context) error {
	if err := q.handOver(ctx); err != nil {
		return err
	}
	s := q.cleanSQL()
	rctx, cancel := context.WithTimeout(ctx, q.wait)
	have, err := q.strings(rctx, s.subs, q.name)
	cancel()
	if err != nil {
		return err
	}
	now := time.Now()
	keep, batch := q.lim.keepKey.Milliseconds(), q.lim.batch
	why := fmt.Sprintf("queue: due for %s and not taken: no Consume handles the subscription, or not as fast as messages come", span(q.lim.stale))
	due := now.Add(-q.lim.stale).UnixMilli()
	for _, sub := range have {
		for _, state := range []int{stateWaiting, stateTaken} {
			if err := q.batches(ctx, s.stale, q.name, sub, state, now.UnixMilli(), why, due, batch, queuehook.Wake{}); err != nil {
				return err
			}
		}
		if err := q.batches(ctx, s.expired, q.name, sub, keep, now.Add(-q.lim.deadFor).UnixMilli(), batch); err != nil {
			return err
		}
		if err := q.batches(ctx, s.over, q.name, sub, keep, q.lim.maxDead, batch); err != nil {
			return err
		}
		if err := q.batches(ctx, s.sweep, q.name, sub, now.UnixMilli(), batch); err != nil {
			return err
		}
	}
	return nil
}

// batches runs a statement of cleanup again until it changes less than a
// batch of rows. Each run is a write of its own (q.write), which waits for
// a connection and the write lock as Publish does. It stops once ctx
// ended: a run that waits then does not run. But nothing interrupts a run
// that started: the driver may run it in one transaction with the writes
// of other callers (group commit), and an interrupt would roll back the
// whole transaction, the others failing with SQLITE_ABORT_ROLLBACK. A run
// changes up to a batch of rows, so the round ends little later for that.
func (q *Queue) batches(ctx context.Context, query string, args ...any) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		start := time.Now()
		res, err := q.write(ctx, query, args...)
		var n int64
		if err == nil {
			n, err = res.RowsAffected()
		}
		if h := q.hook; h != nil && h.run != nil {
			h.run(query, start, time.Since(start), n)
		}
		if err != nil {
			return err
		}
		if n < int64(q.lim.batch) {
			return nil
		}
	}
}

// strings gives the first column of the rows of a query.
func (q *Queue) strings(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := q.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// span says d in days when it is whole days, as the limits are.
func span(d time.Duration) string {
	const day = 24 * time.Hour
	switch {
	case d == day:
		return "1 day"
	case d > 0 && d%day == 0:
		return fmt.Sprintf("%d days", d/day)
	}
	return d.String()
}
