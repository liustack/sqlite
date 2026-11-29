// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// Package queue is a queue of messages kept in a SQLite database opened with
// github.com/liustack/sqlite: a channel that does not lose what was sent.
//
//	q, err := queue.New(ctx, db, "emails")
//	err = q.Push(ctx, tx, body) // tx is db, or a transaction of db
//	m, err := q.Pop(ctx)        // waits for a message
//	// handle m.Body
//	err = m.Ack(ctx)
//
// A message pushed and committed stays in the database until a Pop takes it
// and its Ack confirms it. One pushed in a transaction is there when the
// transaction commits, with what else the transaction wrote, and never if it
// is rolled back.
//
// Delivery is at least once. A message that was taken and not confirmed
// within the time limit of the queue is taken again by a later Pop, as is
// one given back with Retry or Release, so the code that handles a message
// must stand getting it twice: Message.ID is the same each time. After
// MaxAttempts takes that were not confirmed, the message is kept as dead and
// is not handed out again.
//
// The processes of one machine that open the database can all push and pop.
// Messages come out oldest first, but two Pops running at once may confirm
// theirs in either order.
package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/liustack/sqlite/internal/queuehook"
)

// DefaultTable is the table a queue keeps its messages in when New is given
// no Table.
const DefaultTable = "liustack_queue"

// The states of a message, as the column state has them.
const (
	stateReady = 0 // waits to be taken, from run_at on
	stateTaken = 1 // taken by a Pop, until run_at
	stateDone  = 2 // confirmed and kept for its key, until run_at
	stateDead  = 3 // not handed out again
)

// ErrExpired is what Ack, Retry, Fail and Release give when the message is
// no longer held by the Pop that returned it: its time limit passed and
// another Pop took it, or it was confirmed before. Nothing was changed.
var ErrExpired = errors.New("queue: the message is no longer held")

// Execer is what Push writes with: a *sql.DB, a *sql.Tx or a *sql.Conn.
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Queue is one queue of a database. It is safe for use by many goroutines.
type Queue struct {
	db          *sql.DB
	name, table string
	timeout     time.Duration
	maxAttempts int
	sig         *queuehook.Signal

	// poll is how often a Pop that waits looks for what another process
	// pushed. keep is how long a confirmed message with a key is kept. gap
	// is the least time between two looks at an empty queue that writes to
	// the file caused.
	poll, keep, gap time.Duration

	// The statements, with the name of the table in them.
	push, probe, next, claim1, expire, body                           string
	ackDelete, ackKeep, retry, fail, release, extend, purgeAny, purge string
	// Those of a batch (batch.go).
	claimN, fetchN, releaseN                            string
	ackDeleteAll, ackKeepAll, releaseAll, extendAll     string
	ackDeleteSome, ackKeepSome, releaseSome, extendSome string

	// looking is held by the Pop that reads the table for all of them (look),
	// and purged, the time of the last clean-up, is its own.
	looking chan struct{}
	purged  time.Time

	// mu guards what follows. No statement runs with it held.
	mu sync.Mutex
	// claiming holds the messages a Pop of this Queue is taking now, so
	// that the next Pop looks past them.
	claiming map[int64]struct{}
	// ready holds what the last look found ready to take and no Pop took
	// yet. Each is checked again as it is taken.
	ready []candidate
	// passed is set by a look that left a message to the Pop taking it,
	// until one of the Pops that take a message is through.
	passed bool
	// The last look that found nothing to take: the count of the signal
	// read before it, when it was, and until when nothing comes due. It
	// holds while the count is the same: what can make a message ready
	// sooner in this process moves the count (a marked write, giveBack,
	// and taken after a look that left a message to a Pop). What another
	// process does is found by the poll.
	empty      bool
	emptyGen   uint64
	emptyAt    time.Time
	emptyUntil time.Time
}

type config struct {
	table       string
	timeout     time.Duration
	maxAttempts int
}

// Option is an option of New.
type Option func(*config)

// Table names the table the queue keeps its messages in, DefaultTable if
// not given: letters, digits and underscores. Queues of one table share it.
func Table(name string) Option { return func(c *config) { c.table = name } }

// Timeout is how long a message stays with the Pop that took it: past it,
// another Pop may take the message again. 5 minutes if not given.
func Timeout(d time.Duration) Option { return func(c *config) { c.timeout = d } }

// MaxAttempts is how many times a message is handed out before it is kept as
// dead. 10 if not given. It counts each Pop that returned the message and
// was not followed by Ack or Release.
func MaxAttempts(n int) Option { return func(c *config) { c.maxAttempts = n } }

// The columns of the table, for New to tell a table of a queue from another
// one of the same name.
var columns = []string{"id", "queue", "body", "state", "run_at", "attempt", "token", "dedup_key", "error", "created_at", "ended_at"}

// New gives the queue name of the database db, which must be a database
// file opened with github.com/liustack/sqlite. It makes the table on first
// use. Timeout and MaxAttempts are the rules of the Pops of this Queue:
// give every process that takes messages of one queue the same.
//
// A Queue has nothing to close.
func New(ctx context.Context, db *sql.DB, name string, opts ...Option) (*Queue, error) {
	c := config{table: DefaultTable, timeout: 5 * time.Minute, maxAttempts: 10}
	for _, o := range opts {
		o(&c)
	}
	switch {
	case name == "":
		return nil, errors.New("queue: the queue has no name")
	case !validTable(c.table):
		return nil, fmt.Errorf("queue: table %q: want letters, digits and underscores, not starting with a digit or with sqlite_", c.table)
	case c.timeout <= 0:
		return nil, fmt.Errorf("queue: timeout %v: want more than 0", c.timeout)
	case c.maxAttempts < 1:
		return nil, fmt.Errorf("queue: %d attempts: want 1 or more", c.maxAttempts)
	}
	q := &Queue{
		db: db, name: name, table: c.table, timeout: c.timeout, maxAttempts: c.maxAttempts,
		poll: time.Second, keep: 7 * 24 * time.Hour, gap: time.Millisecond,
		claiming: map[int64]struct{}{}, looking: make(chan struct{}, 1),
	}
	if err := q.signal(ctx); err != nil {
		return nil, err
	}
	if err := q.setUp(ctx); err != nil {
		return nil, err
	}
	// The table is named with its database: a temporary table of the same
	// name on a connection would be found first.
	t := "main." + q.table
	q.push = `INSERT INTO ` + t + `(queue, body, state, run_at, dedup_key, created_at) VALUES (?1, ?2, 0, ?3, ?4, ?5)
		ON CONFLICT(queue, dedup_key) WHERE dedup_key IS NOT NULL DO NOTHING`
	q.probe = `SELECT id, state, attempt, token FROM ` + t + ` WHERE queue = ?1 AND state IN (0, 1) AND run_at <= ?2 ORDER BY run_at, id LIMIT ?3`
	q.next = `SELECT (SELECT min(run_at) FROM ` + t + ` WHERE queue = ?1 AND state = 0 AND run_at > ?2), (SELECT min(run_at) FROM ` + t + ` WHERE queue = ?1 AND state = 1 AND run_at > ?2)`
	q.claim1 = `UPDATE ` + t + ` SET state = 1, attempt = attempt + 1, token = ?2, run_at = ?1 WHERE id = ?3 AND token = ?4 AND state = ?5 AND run_at <= ?6`
	q.expire = `UPDATE ` + t + ` SET state = 3, error = ?1, ended_at = ?2 WHERE id = ?3 AND token = ?4 AND state = 1 AND run_at <= ?2`
	q.body = `SELECT body, dedup_key IS NOT NULL FROM ` + t + ` WHERE id = ?1 AND token = ?2 AND state = 1`
	q.ackDelete = `DELETE FROM ` + t + ` WHERE id = ?1 AND token = ?2 AND state = 1`
	q.ackKeep = `UPDATE ` + t + ` SET state = 2, body = x'', run_at = ?1, ended_at = ?2 WHERE id = ?3 AND token = ?4 AND state = 1`
	q.retry = `UPDATE ` + t + ` SET state = CASE WHEN attempt >= ?1 THEN 3 ELSE 0 END, run_at = ?2, error = ?3,
		ended_at = CASE WHEN attempt >= ?1 THEN ?4 END WHERE id = ?5 AND token = ?6 AND state = 1`
	q.fail = `UPDATE ` + t + ` SET state = 3, error = ?1, ended_at = ?2 WHERE id = ?3 AND token = ?4 AND state = 1`
	q.release = `UPDATE ` + t + ` SET state = 0, attempt = attempt - 1, run_at = ?1 WHERE id = ?2 AND token = ?3 AND state = 1`
	q.extend = `UPDATE ` + t + ` SET run_at = ?1 WHERE id = ?2 AND token = ?3 AND state = 1`
	q.purgeAny = `SELECT 1 FROM ` + t + ` WHERE queue = ?1 AND state = 2 AND run_at <= ?2 LIMIT 1`
	q.purge = `DELETE FROM ` + t + ` WHERE id IN (SELECT id FROM ` + t + ` WHERE queue = ?1 AND state = 2 AND run_at <= ?2 LIMIT ` + fmt.Sprint(purgeBatch) + `)`
	q.batchSQL(t)
	return q, nil
}

// validTable says whether name can stand in a statement as it is.
func validTable(name string) bool {
	if name == "" || len(name) > 64 || strings.HasPrefix(strings.ToLower(name), "sqlite_") {
		return false
	}
	for i, r := range name {
		switch {
		case r == '_', 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z':
		case '0' <= r && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// signal finds the signal of the file of the database, which also tells
// that the driver is the right one.
func (q *Queue) signal(ctx context.Context) error {
	if queuehook.Of == nil {
		return errors.New("queue: the database is not opened with github.com/liustack/sqlite")
	}
	c, err := q.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	err = c.Raw(func(driverConn any) (err error) {
		q.sig, err = queuehook.Of(driverConn)
		return err
	})
	if err != nil {
		return fmt.Errorf("queue: %w: a queue needs a database file opened with github.com/liustack/sqlite", err)
	}
	return nil
}

// setUp makes the table and its indexes if they are not there, and checks
// that the table is one of a queue.
func (q *Queue) setUp(ctx context.Context) error {
	t := q.table
	var indexes int
	err := q.db.QueryRowContext(ctx, `SELECT count(*) FROM main.sqlite_schema WHERE type = 'index' AND tbl_name = ?1 AND name IN (?2, ?3)`,
		t, t+"_due", t+"_key").Scan(&indexes)
	if err != nil {
		return err
	}
	if indexes < 2 {
		tx, err := q.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for _, s := range []string{
			`CREATE TABLE IF NOT EXISTS main.` + t + ` (
				id         INTEGER PRIMARY KEY AUTOINCREMENT,
				queue      TEXT    NOT NULL,
				body       BLOB    NOT NULL,
				state      INTEGER NOT NULL,
				run_at     INTEGER NOT NULL,
				attempt    INTEGER NOT NULL DEFAULT 0,
				token      INTEGER NOT NULL DEFAULT 0,
				dedup_key  TEXT,
				error      TEXT,
				created_at INTEGER NOT NULL,
				ended_at   INTEGER
			) STRICT`,
			`CREATE INDEX IF NOT EXISTS main.` + t + `_due ON ` + t + `(queue, state, run_at)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS main.` + t + `_key ON ` + t + `(queue, dedup_key) WHERE dedup_key IS NOT NULL`,
		} {
			if _, err := tx.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("queue: table %s: %w", t, err)
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	rows, err := q.db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?1, 'main')`, t)
	if err != nil {
		return err
	}
	defer rows.Close()
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range columns {
		if !have[c] {
			return fmt.Errorf("queue: table %s is there and is not the table of a queue: it has no column %s", t, c)
		}
	}
	return nil
}

type pushConfig struct {
	delay time.Duration
	key   string
}

// PushOption is an option of Push.
type PushOption func(*pushConfig)

// Delay keeps the message from being taken until d has passed.
func Delay(d time.Duration) PushOption { return func(c *pushConfig) { c.delay = d } }

// Key lets only one message with this key into the queue: a Push with a key
// the queue already has a message for does nothing, and returns nil. The
// queue has it while the message waits, while it is handled, for 7 days
// after its Ack, and for as long as it is kept as dead. An empty key is no
// key.
func Key(key string) PushOption { return func(c *pushConfig) { c.key = key } }

// due gives the time, in milliseconds, a message waits for when it is
// delayed from now. The table keeps milliseconds, so the time is rounded up:
// rounded down, the message could be taken up to a millisecond early.
func due(now time.Time, delay time.Duration) int64 {
	if delay <= 0 {
		return now.UnixMilli()
	}
	return now.Add(delay).Add(time.Millisecond - 1).UnixMilli()
}

// Push adds a message to the queue. tx is the database the queue was made
// with, or a transaction of it: then the message is there once the
// transaction commits, and never if it is rolled back.
//
// Pushed with the database itself, the message is as durable when Push
// returns as any committed write (the synchronous setting of the database).
func (q *Queue) Push(ctx context.Context, tx Execer, body []byte, opts ...PushOption) error {
	var c pushConfig
	for _, o := range opts {
		o(&c)
	}
	if body == nil {
		body = []byte{} // nil would be NULL
	}
	var key any
	if c.key != "" {
		key = c.key
	}
	now := time.Now()
	args := []any{q.name, body, due(now, c.delay), key, now.UnixMilli(), queuehook.Wake{}}
	if tx == Execer(q.db) {
		_, err := q.exec(ctx, q.push, args...)
		return err
	}
	_, err := tx.ExecContext(ctx, q.push, args...)
	return err
}

// abortRollback is SQLITE_ABORT_ROLLBACK, as the driver's error gives it
// with ExtendedCode.
const abortRollback = 4 | 2<<8

// exec runs a statement of the queue's own on the database, not in a
// transaction of the caller. Group commit may run it in a batch with the
// writes of other callers, and when one of those ends the batch (its caller
// left as it ran, say), every write of the batch is rolled back and the
// others are answered SQLITE_ABORT_ROLLBACK: whether to run them again is
// theirs to say. A statement of the queue does the same whenever it runs, so
// it runs again, this time in a transaction of its own: a transaction is in
// no batch, so no other caller can end it, and a program whose writes are
// cut short again and again cannot keep the queue from its turn. Nothing
// else gives that code to a statement that is not in a transaction.
func (q *Queue) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	res, err := q.db.ExecContext(ctx, query, args...)
	var e interface{ ExtendedCode() int }
	if err == nil || !errors.As(err, &e) || e.ExtendedCode() != abortRollback {
		return res, err
	}
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	res, err = tx.ExecContext(ctx, query, args...)
	if err != nil {
		tx.Rollback()
		return nil, err
	}
	return res, tx.Commit()
}

// Message is a message a Pop took. The Pop that returned it holds it until
// one of Ack, Retry, Fail and Release, or until another Pop takes it after
// Deadline. A Message is for one goroutine at a time.
type Message struct {
	// ID is the same each time the message is handed out, and no other
	// message of the table ever has it.
	ID   int64
	Body []byte
	// Attempt is 1 the first time the message is handed out.
	Attempt int
	// Deadline is when another Pop may take the message again. Extend
	// moves it.
	Deadline time.Time

	q     *Queue
	token int64
	keyed bool
}

// candidate is a message a look found ready to take.
type candidate struct {
	id, token      int64
	state, attempt int
}

// Pop takes the oldest message that is ready, and waits for one if there is
// none, until ctx is done. A message is ready when it was pushed and its
// delay has passed, when it was given back, or when the Pop that took it
// did not confirm it in time.
//
// The attempt counts from the moment the message is taken: if the process
// dies before the caller sees the message, that attempt is spent.
func (q *Queue) Pop(ctx context.Context) (*Message, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// The count is read before the look: a write that ends after it
		// closes fired, so the look that found nothing can sleep on it.
		gen, fired := q.sig.Wait()
		m, until, listen, err := q.take(ctx, gen)
		if err != nil || m != nil {
			return m, err
		}
		if !listen {
			fired = nil
		}
		t := time.NewTimer(time.Until(until))
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-fired:
			t.Stop()
		case <-t.C:
		}
	}
}

// take takes a message if one is ready. If none is, until is when to look
// again, and listen whether a write to the file is a reason to look sooner.
func (q *Queue) take(ctx context.Context, gen uint64) (m *Message, until time.Time, listen bool, err error) {
	for {
		c, until, listen, err := q.candidate(ctx, gen)
		if c == nil {
			return nil, until, listen, err
		}
		if m, err := q.takeOne(ctx, c); err != nil || m != nil {
			return m, time.Time{}, false, err
		}
	}
}

// takeOne takes the message c for the caller. It gives nil if c is no
// longer to be had.
func (q *Queue) takeOne(ctx context.Context, c *candidate) (*Message, error) {
	token, deadline, err := q.claim(ctx, c)
	q.taken(c.id, token != 0)
	if err != nil || token == 0 {
		return nil, err
	}
	return q.fetch(ctx, c, token, deadline)
}

// candidate gives a message to go for, out of what the last look found. If
// that is used up it looks again: one Pop of the Queue at a time, the others
// wait for it or for their context. If nothing is ready, until and listen
// are as take gives them.
func (q *Queue) candidate(ctx context.Context, gen uint64) (c *candidate, until time.Time, listen bool, err error) {
	looking := false
	defer func() {
		if looking {
			<-q.looking
		}
	}()
	for {
		q.mu.Lock()
		if len(q.ready) > 0 {
			c := q.ready[0]
			q.ready = q.ready[1:]
			q.claiming[c.id] = struct{}{}
			q.mu.Unlock()
			return &c, time.Time{}, false, nil
		}
		now := time.Now()
		if q.empty {
			if q.emptyGen == gen && now.Before(q.emptyUntil) {
				// Another Pop looked since the last write.
				until = q.emptyUntil
				q.mu.Unlock()
				return nil, until, true, nil
			}
			if d := q.gap - now.Sub(q.emptyAt); d > 0 && q.emptyGen != gen {
				// A write, and the queue was empty a moment ago: on a
				// database busy with other writes, an empty queue is
				// not read for each of them.
				q.mu.Unlock()
				return nil, now.Add(d), false, nil
			}
		}
		q.mu.Unlock()
		if !looking {
			select {
			case q.looking <- struct{}{}:
				looking = true
				continue // another Pop may have looked meanwhile
			case <-ctx.Done():
				return nil, time.Time{}, false, ctx.Err()
			}
		}
		until, err := q.look(ctx, gen, now)
		if err != nil {
			return nil, time.Time{}, false, err
		}
		if !until.IsZero() {
			return nil, until, true, nil
		}
	}
}

// taken ends the taking of message id by a Pop, which got it or did not.
func (q *Queue) taken(id int64, got bool) {
	q.mu.Lock()
	delete(q.claiming, id)
	if !got {
		// Another process takes messages too, a Retry came first, or the
		// message was out of attempts: what the look found is no longer
		// what is there.
		q.ready = nil
	}
	tell := q.passed
	q.passed = false
	q.mu.Unlock()
	if tell {
		// A look left this message to this Pop, so what it found held
		// only until now: the message is back, or has a time limit the
		// look did not see. Those that sleep on that look are woken.
		q.sig.Fire()
	}
}

// lookBatch is how many messages one look reads for the Pops to come: the
// Pops of a Queue look one at a time, and take what was found side by side.
const lookBatch = 64

// look reads the messages ready to take that no Pop of this Queue is taking,
// oldest first, into q.ready. If there is none, until is when the next one
// comes due, or when to look for what another process pushed, and the look
// is remembered with gen, the count of the signal read before it. The caller
// holds q.looking and not q.mu: no statement runs with q.mu held, so that a
// Pop never waits for the database of another Pop without its context.
func (q *Queue) look(ctx context.Context, gen uint64, now time.Time) (until time.Time, err error) {
	if err := q.cleanUp(ctx, now); err != nil {
		return time.Time{}, err
	}
	q.mu.Lock()
	limit := lookBatch + len(q.claiming)
	q.mu.Unlock()
	rows, err := q.db.QueryContext(ctx, q.probe, q.name, now.UnixMilli(), limit)
	if err != nil {
		return time.Time{}, err
	}
	defer rows.Close()
	var found []candidate
	for rows.Next() {
		var x candidate
		if err := rows.Scan(&x.id, &x.state, &x.attempt, &x.token); err != nil {
			return time.Time{}, err
		}
		found = append(found, x)
	}
	if err := rows.Err(); err != nil {
		return time.Time{}, err
	}
	// Only a look fills q.ready, and a Pop goes for what is in it: no
	// taking began since the statement ran. One that ended since took its
	// message out of q.claiming, and that message, if it is in found, is
	// tried again and found changed.
	q.mu.Lock()
	for _, x := range found {
		if _, busy := q.claiming[x.id]; busy {
			q.passed = true
		} else {
			q.ready = append(q.ready, x)
		}
	}
	if len(q.ready) > 0 {
		q.empty = false
		q.mu.Unlock()
		return time.Time{}, nil
	}
	q.mu.Unlock()
	// Nothing to take: when does the next message come due? What is ready
	// now and was left to the Pop taking it is not counted: that Pop tells
	// when it is through (taken).
	var ready, taken sql.NullInt64
	if err := q.db.QueryRowContext(ctx, q.next, q.name, now.UnixMilli()).Scan(&ready, &taken); err != nil {
		return time.Time{}, err
	}
	until = now.Add(q.poll)
	for _, at := range []sql.NullInt64{ready, taken} {
		if t := time.UnixMilli(at.Int64); at.Valid && t.Before(until) {
			until = t
		}
	}
	q.mu.Lock()
	q.empty, q.emptyGen, q.emptyAt, q.emptyUntil = true, gen, now, until
	q.mu.Unlock()
	return until, nil
}

// claim takes c for the caller, and gives the token of its hold and when
// the hold ends. The token is 0 if c is no longer to be had: another Pop or
// process took it, a Retry changed it, or its last attempt ran out of time
// and it is dead now.
//
// The token is a number no other hold has, so that a statement that names
// it changes this hold or nothing: a counter would be the same for two
// Queues that go for one message at once.
func (q *Queue) claim(ctx context.Context, c *candidate) (token int64, deadline time.Time, err error) {
	now := time.Now()
	if c.state == stateTaken && c.attempt >= q.maxAttempts {
		_, err := q.exec(ctx, q.expire, "queue: not confirmed in time", now.UnixMilli(), c.id, c.token)
		return 0, time.Time{}, err
	}
	token = rand.Int64N(math.MaxInt64) + 1
	deadline = time.UnixMilli(due(now, q.timeout))
	res, err := q.exec(ctx, q.claim1, deadline.UnixMilli(), token, c.id, c.token, c.state, now.UnixMilli())
	if err != nil {
		// With ctx done as the statement ran, it may be committed.
		q.giveBack(c.id, token)
		return 0, time.Time{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return 0, time.Time{}, err
	}
	return token, deadline, nil
}

// fetch reads the message c that the caller took with token. It gives nil
// if the caller no longer holds it: its time limit passed before this, and
// another took it.
func (q *Queue) fetch(ctx context.Context, c *candidate, token int64, deadline time.Time) (*Message, error) {
	m := &Message{ID: c.id, Attempt: c.attempt + 1, Deadline: deadline, q: q, token: token}
	switch err := q.db.QueryRowContext(ctx, q.body, c.id, token).Scan(&m.Body, &m.keyed); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		q.giveBack(m.ID, m.token)
		return nil, err
	}
	return m, nil
}

// giveBack puts back a message that was taken, or may have been, and that
// the caller will not get: as Release, so the attempt does not count. If it
// fails, the message is taken again once its time limit has passed, and the
// attempt counts.
func (q *Queue) giveBack(id, token int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	q.exec(ctx, q.release, time.Now().UnixMilli(), id, token, queuehook.Wake{})
	// A Pop that saw this message being taken and went to sleep looks again.
	q.mu.Lock()
	q.empty = false
	q.mu.Unlock()
	q.sig.Fire()
}

// purgeEvery is how often a Pop looks for confirmed messages kept long
// enough, and purgeBatch the most it deletes at once.
const (
	purgeEvery = time.Minute
	purgeBatch = 100
)

// cleanUp deletes confirmed messages of the queue that were kept for their
// key long enough. The caller holds q.looking.
func (q *Queue) cleanUp(ctx context.Context, now time.Time) error {
	if now.Sub(q.purged) < purgeEvery {
		return nil
	}
	var one int
	switch err := q.db.QueryRowContext(ctx, q.purgeAny, q.name, now.UnixMilli()).Scan(&one); {
	case errors.Is(err, sql.ErrNoRows):
		q.purged = now
		return nil
	case err != nil:
		return err
	}
	res, err := q.exec(ctx, q.purge, q.name, now.UnixMilli())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n < purgeBatch {
		q.purged = now // else there may be more: the next Pop goes on
		return err
	}
	return nil
}

// Ack confirms the message: it is handled, and is not handed out again. A
// message with no key is deleted. One with a key is kept for 7 days, without
// its body, so that the key stays taken.
func (m *Message) Ack(ctx context.Context) error {
	if m.keyed {
		now := time.Now()
		return m.confirm(ctx, m.q.ackKeep, now.Add(m.q.keep).UnixMilli(), now.UnixMilli(), m.ID, m.token)
	}
	return m.confirm(ctx, m.q.ackDelete, m.ID, m.token)
}

// Retry gives the message back to be taken again after delay, and notes
// cause in the column error. The attempt counts: if it was the last one,
// the message is kept as dead.
func (m *Message) Retry(ctx context.Context, delay time.Duration, cause error) error {
	now := time.Now()
	return m.confirm(ctx, m.q.retry, m.q.maxAttempts, due(now, delay), errText(cause), now.UnixMilli(), m.ID, m.token, queuehook.Wake{})
}

// Fail keeps the message as dead, with cause in the column error: it is not
// handed out again, whatever attempts it had left.
func (m *Message) Fail(ctx context.Context, cause error) error {
	return m.confirm(ctx, m.q.fail, errText(cause), time.Now().UnixMilli(), m.ID, m.token)
}

// Release gives the message back as it was before the Pop: it can be taken
// again at once, and the attempt does not count. It is for a process that
// stops before it handled the message.
func (m *Message) Release(ctx context.Context) error {
	return m.confirm(ctx, m.q.release, time.Now().UnixMilli(), m.ID, m.token, queuehook.Wake{})
}

// Extend moves the time limit of the message to d from now, for a handler
// that needs longer than Timeout: no other Pop takes the message before
// then. Deadline is the new limit when it returns nil. The attempt goes on,
// and is not counted again.
//
// It returns ErrExpired when the message is no longer held. Like Ack, an
// Extend that comes past the limit still counts if no other Pop has taken
// the message since.
//
// Nothing extends a message by itself: a handler that hangs keeps its
// message only as long as it goes on asking.
func (m *Message) Extend(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return fmt.Errorf("queue: extend by %v: want more than 0", d)
	}
	deadline := time.UnixMilli(due(time.Now(), d))
	args := []any{deadline.UnixMilli(), m.ID, m.token}
	if deadline.Before(m.Deadline) {
		// The message can be taken sooner than a Pop that sleeps knows.
		args = append(args, queuehook.Wake{})
	}
	if err := m.confirm(ctx, m.q.extend, args...); err != nil {
		return err
	}
	m.Deadline = deadline
	return nil
}

// confirm runs a statement that changes the message only while this Pop
// holds it.
func (m *Message) confirm(ctx context.Context, query string, args ...any) error {
	res, err := m.q.exec(ctx, query, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrExpired
	}
	return nil
}

// errText is cause for the column error, NULL for none.
func errText(cause error) any {
	if cause == nil {
		return nil
	}
	return cause.Error()
}
