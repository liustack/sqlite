// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// Package queue keeps queues of messages in a SQLite database opened with
// github.com/liustack/sqlite: work a request should not wait for, or should
// only start once its own writes are committed.
//
//	q, err := queue.New(ctx, db, "emails")
//	err = q.Publish(ctx, body)
//	err = q.Consume(ctx, func(ctx context.Context, m *queue.Message) error {
//		return send(ctx, m.Body) // nil: handled, an error or a panic: again later
//	})
//
// A message published and committed stays in the database file until it is
// handled. PublishTx publishes in a transaction of the program, so that the
// message is there with what else the transaction wrote, and never if it
// is rolled back.
//
// A queue with named subscriptions, declared with Subscriptions, gives each
// message to each of them.
//
// A queue cleans up after itself. A message that came due and is not taken
// for 7 days is dead. A dead message is deleted 30 days after it died, or
// once its subscription has 10,000 dead messages that died after it. What is
// left of a message kept for its key is deleted once the key is no longer
// kept. A process cleans up each queue it uses at most once a minute, in a
// round that runs in a goroutine of its own. Consume starts one as it
// starts, unless one started in the last minute, and one each minute
// after, and waits for its round before it returns. New, Publish and
// PublishTx start one once the process has used the queue for a minute,
// and do not wait for it: when the program closes the database, such a
// round stops, but may still end the statement it runs after Close
// returned. A round that fails stops, and the next one tries again.
//
// Queue v0.2 kept the messages in the table liustack_queue, unless given a
// Table. New of a queue given no Table moves the messages of the queue from
// there, and each round of cleanup moves those that processes of v0.2 left
// since: a message that waits, or whose hold ended, waits here, with when
// it is due, its key and its takes. One that was confirmed keeps its key as
// long as v0.2 would have. One that is dead is dead from the move on. A
// message that a process of v0.2 holds moves once it is confirmed or its
// hold ends, so that processes of both versions can run at once while the
// program is deployed. Meanwhile a queue lets in one message with a key,
// whichever version pushes or publishes it: New puts triggers on the table
// of v0.2, which run inside the writes of v0.2 and check its keys against
// the table of this version. The table of v0.2 is left in place: once no
// process of v0.2 runs and it has no rows, the program may drop it, and its
// triggers go with it. The triggers write to the table of this version: as
// long as they are there, a write of v0.2 that adds or deletes a message
// fails without that table. Going back to v0.2 once its table was dropped,
// or on a database this version made, is not supported: v0.2 would start
// from nothing, giving IDs from 1 again and knowing none of the keys the
// queue has.
package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/liustack/sqlite/internal/queuehook"
)

// defaultTable is the table of messages when New is given no Table. Its
// subscriptions are in defaultTable + "_subs".
const defaultTable = "_liustack_queue"

// maxSubscriptions is the most named subscriptions a queue has.
const maxSubscriptions = 64

// noBusyWait is how long Publish waits for a connection when the busy
// timeout of the database is 0: as long as with the busy timeout the driver
// sets when the DSN sets none.
const noBusyWait = 5 * time.Second

// The states of a row of the table of messages, as the column state has
// them. A row is a message for one subscription. A dead message is handed
// out to a Consume with Dead as a live one is to the others, and is given
// up with run_at never.
const (
	stateWaiting  = 0 // to be handed out from run_at on
	stateTaken    = 1 // handed out, until run_at
	stateDone     = 2 // handled, kept with no body for its key until run_at
	stateDead     = 3 // dead: handed out as many times as it may be, or NoRetry
	stateDeadHeld = 4 // dead, handed out to a Consume with Dead until run_at
)

// never is the run_at of a dead message given up: no Consume hands it out
// again.
const never = math.MaxInt64

// Queue is one queue of a database. It is safe for use by many goroutines.
type Queue struct {
	db   *sql.DB
	name string
	// table is the table of messages, and subs the table of subscriptions,
	// both named with their database: a temporary table of the same name
	// on a connection would be found first.
	table, subs string
	sig         *queuehook.Signal
	// reg is the queue as the driver holds it for sqlite.Stats: each round
	// of cleanup gives it the messages it counted (count).
	reg *queuehook.Queue
	// fromV02 says the queue is on the default table, the one the messages
	// of the table of v0.2 (oldTable) move to.
	fromV02 bool
	// wait is how long Publish waits for a connection and the write lock,
	// the two together: the busy timeout of the database, or noBusyWait.
	wait time.Duration

	// The statements of Publish, with the names of the tables in them:
	// without a key and with one.
	publish, publishKey string

	lim limits
	cl  *cleaner
	// hook, when set by a test, is told of cleanup as it runs.
	hook *cleanHook
}

// A cleanHook is told of cleanup as it runs, for a test. Each field may be
// nil.
type cleanHook struct {
	// tick: a tick of the ticker of a Consume, due at due (the time the
	// ticker sends) and received at got, and whether a round started on it.
	tick func(due, got time.Time, started bool)
	// begin and end: a round, started by a Consume or a Publish (by), as it
	// begins, and once it ended with err.
	begin func(by string)
	end   func(by string, err error)
	// run: a run of a statement of cleanup that writes, query, which began
	// to wait for a connection at start, ran for d and changed rows rows.
	run func(query string, start time.Time, d time.Duration, rows int64)
}

// limits is how long the queue keeps what, and how it cleans up. Tests make
// them short.
type limits struct {
	// keepKey is how long a message keeps its key once no subscription has
	// it to handle: from when it was handled, or deleted while dead.
	keepKey time.Duration
	// deadFor is how long a dead message is kept from when it died, and
	// maxDead how many a subscription keeps at most.
	deadFor time.Duration
	maxDead int
	// stale is how long a message that came due waits to be taken before
	// it is dead.
	stale time.Duration
	// every is how often a process cleans a queue up, and batch the most
	// rows one statement of cleanup changes.
	every time.Duration
	batch int
}

func defaultLimits() limits {
	return limits{
		keepKey: 24 * time.Hour,
		deadFor: 30 * 24 * time.Hour,
		maxDead: 10000,
		stale:   7 * 24 * time.Hour,
		every:   time.Minute,
		batch:   1000,
	}
}

type config struct {
	table string
	subs  []string
	lim   limits
}

// Option is an option of New.
type Option func(*config)

// Table names the table the queue keeps its messages in: letters, digits
// and underscores. Its subscriptions are kept in the table of that name
// with "_subs" after it. The queues of one table share it. If not given,
// the tables are _liustack_queue and _liustack_queue_subs. A table of queue
// v0.2 cannot be given: New fails and says so.
func Table(name string) Option { return func(c *config) { c.table = name } }

// Subscriptions declares named subscriptions of the queue: each message
// published from then on goes to each of them, and each is handled on its
// own. They are kept in the database, so a process that only publishes
// need not declare them. A queue has at most 64.
//
// The first time a queue gets named subscriptions, the messages of its
// default subscription that are not handled yet go to each of them, the
// dead ones too, so that what a process published before the one that
// declares them started is not left behind. A message that a handler of
// the default subscription holds goes once the hold ends, and the context
// of the handler is cancelled before (Consume): the message may then be
// handled twice, but not at once by a handler that stops when its context
// is cancelled, as at MaxRun. From then on the default subscription
// gets no message, and a Consume of it that runs takes none and returns
// the error a Consume of it started then gets (Consume). New hands the
// messages over a batch at a time, so that other writes go on in between,
// and returns once it is done. A New that stops before, as when its ctx
// ends, leaves the rest to the next New or round of cleanup of the queue.
// A subscription declared later gets only what is published after it, and
// what is left to hand over then: declare all the subscriptions of a queue
// in one New.
func Subscriptions(names ...string) Option {
	return func(c *config) { c.subs = append(c.subs, names...) }
}

// New gives the queue name of the database db, which must be a database
// file opened with github.com/liustack/sqlite. It makes the tables on first
// use, moves the messages of the queue from the table of queue v0.2 if the
// database has it, and declares the subscriptions given.
//
// A Queue has nothing to close. A round of cleanup that Publish started
// stops once the program closes the database, and the one a Consume started
// stops before Consume returns.
func New(ctx context.Context, db *sql.DB, name string, opts ...Option) (*Queue, error) {
	c := config{table: defaultTable, lim: defaultLimits()}
	for _, o := range opts {
		o(&c)
	}
	switch {
	case name == "":
		return nil, errors.New("queue: the queue has no name")
	case !validTable(c.table):
		return nil, fmt.Errorf("queue: table %q: want letters, digits and underscores, not starting with a digit or with sqlite_", c.table)
	case len(c.subs) > maxSubscriptions:
		return nil, fmt.Errorf("queue: %d subscriptions, and a queue has at most %d", len(c.subs), maxSubscriptions)
	}
	for i, s := range c.subs {
		switch {
		case s == "":
			return nil, errors.New("queue: a subscription with no name")
		case slices.Contains(c.subs[:i], s):
			return nil, fmt.Errorf("queue: subscription %q is given twice", s)
		}
	}
	q := &Queue{db: db, name: name, table: "main." + c.table, subs: "main." + c.table + "_subs", lim: c.lim,
		// SQLite does not tell apart names of tables in other cases of ASCII
		// letters.
		fromV02: strings.EqualFold(c.table, defaultTable)}
	if err := q.signal(ctx); err != nil {
		return nil, err
	}
	if err := q.setUp(ctx, c.table); err != nil {
		return nil, err
	}
	var ms int64
	if err := db.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&ms); err != nil {
		return nil, err
	}
	q.wait = time.Duration(ms) * time.Millisecond
	if q.wait <= 0 {
		// SQLite then gives up on a lock at once, and the pool would wait
		// for a connection for ever.
		q.wait = noBusyWait
	}
	// Before the subscriptions are declared: the first of them get the
	// messages moved, as they get those of the default subscription.
	if err := q.migrate(ctx); err != nil {
		return nil, err
	}
	if len(c.subs) > 0 {
		if err := q.declare(ctx, c.subs); err != nil {
			return nil, err
		}
	}
	// Also when this New declared none: another may have stopped before it
	// handed them all over.
	if err := q.handOver(ctx); err != nil {
		return nil, err
	}
	// The subscriptions of the queue when the message is published.
	subs := q.subsSQL()
	q.publish = `INSERT INTO ` + q.table + ` (queue, sub, state, run_at, body, published_at)
		SELECT ?1, sub, 0, ?2, ?3, ?4 FROM (` + subs + `)`
	// A row with the key takes it, but for a message handled whose key is
	// kept no more (state 2 until run_at), which cleanup deletes later. It
	// is kept no more by the time the write runs, not the time Publish
	// began to wait for it.
	q.publishKey = `INSERT INTO ` + q.table + ` (queue, sub, state, run_at, body, published_at, dedup_key)
		SELECT ?1, sub, 0, ?2, ?3, ?4, ?5 FROM (` + subs + `)
		WHERE NOT EXISTS (SELECT 1 FROM ` + q.table + ` WHERE queue = ?1 AND dedup_key = ?5 AND NOT (state = 2 AND run_at <= ` + nowMS + `))`
	// SQLite does not tell apart names of tables in other cases of ASCII
	// letters, and the name has no other letters (validTable).
	q.cl = cleanerOf(db, strings.ToLower(c.table), name, c.lim.every)
	if err := q.register(ctx, c.table); err != nil {
		return nil, err
	}
	q.startClean()
	return q, nil
}

// register gives the queue to sqlite.Stats, which lists it while db has a
// connection to its file. Last in New: a New that fails lists nothing.
func (q *Queue) register(ctx context.Context, table string) error {
	c, err := q.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	return c.Raw(func(driverConn any) (err error) {
		q.reg, err = queuehook.Register(driverConn, table, q.name)
		return err
	})
}

// subsSQL gives the subscriptions of queue ?1, one in each row (sub): its
// named subscriptions, or the default one when it has none.
func (q *Queue) subsSQL() string {
	return `SELECT sub FROM ` + q.subs + ` WHERE queue = ?1
		UNION ALL SELECT '' WHERE NOT EXISTS (SELECT 1 FROM ` + q.subs + ` WHERE queue = ?1)`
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

// The columns of the tables, for New to tell the tables of a queue from
// others of the same names.
var (
	messageColumns = []string{"id", "queue", "sub", "state", "run_at", "attempt", "token", "body", "dedup_key", "error", "published_at", "dead_at", "dead_attempt"}
	subColumns     = []string{"queue", "sub", "declared_at"}
)

// setUp makes the tables of the queue and their indexes if they are not
// there, and checks that tables of those names are the queue's. table is
// the name of the table of messages.
//
// A row of the table of messages is a message for one subscription, the
// default one (”) or a named one. The indexes:
//
//   - _due finds the messages of a subscription by state and run_at: those
//     to hand out, oldest first (with the id the index ends with), when the
//     next comes due, the hold that ends first, and those to clean up.
//   - _key finds the rows with a key, for Publish to know whether the key
//     is taken in the queue.
//   - _dead has the dead messages only, by subscription and when they
//     died: to count them, list them, and delete the oldest. A row is dead
//     when dead_at is set.
func (q *Queue) setUp(ctx context.Context, table string) error {
	var old bool
	if err := q.db.QueryRowContext(ctx, isOldSQL, table).Scan(&old); err != nil {
		return err
	}
	if old {
		return fmt.Errorf("queue: %s is a table of queue v0.2: give Table another name, or none, since this version keeps its messages in a table of its own, and moves there by itself only those of %s, the table of v0.2 when it was given no Table", table, oldTable)
	}
	subs := table + "_subs"
	var have int
	err := q.db.QueryRowContext(ctx, `SELECT count(*) FROM main.sqlite_schema
		WHERE type = 'table' AND name IN (?1, ?2) OR type = 'index' AND tbl_name = ?1 AND name IN (?3, ?4, ?5)`,
		table, subs, table+"_due", table+"_key", table+"_dead").Scan(&have)
	if err != nil {
		return err
	}
	if have < 5 {
		tx, err := q.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var made, old bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM main.sqlite_schema WHERE type = 'table' AND name = ?1 COLLATE NOCASE)`, table).Scan(&made); err != nil {
			return err
		}
		if !made && q.fromV02 {
			if err := tx.QueryRowContext(ctx, isOldSQL, oldTable).Scan(&old); err != nil {
				return err
			}
		}
		for _, s := range []string{
			`CREATE TABLE IF NOT EXISTS main.` + table + ` (
				id           INTEGER PRIMARY KEY AUTOINCREMENT,
				queue        TEXT    NOT NULL,
				sub          TEXT    NOT NULL,
				state        INTEGER NOT NULL,
				run_at       INTEGER NOT NULL,
				attempt      INTEGER NOT NULL DEFAULT 0,
				token        INTEGER NOT NULL DEFAULT 0,
				body         BLOB    NOT NULL,
				dedup_key    TEXT,
				error        TEXT,
				published_at INTEGER NOT NULL,
				dead_at      INTEGER,
				dead_attempt INTEGER NOT NULL DEFAULT 0
			) STRICT`,
			`CREATE INDEX IF NOT EXISTS main.` + table + `_due ON ` + table + `(queue, sub, state, run_at)`,
			`CREATE INDEX IF NOT EXISTS main.` + table + `_key ON ` + table + `(queue, dedup_key) WHERE dedup_key IS NOT NULL`,
			`CREATE INDEX IF NOT EXISTS main.` + table + `_dead ON ` + table + `(queue, sub, dead_at) WHERE dead_at IS NOT NULL`,
			`CREATE TABLE IF NOT EXISTS main.` + subs + ` (
				queue       TEXT    NOT NULL,
				sub         TEXT    NOT NULL,
				declared_at INTEGER NOT NULL,
				PRIMARY KEY (queue, sub)
			) STRICT, WITHOUT ROWID`,
		} {
			if _, err := tx.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("queue: table %s: %w", table, err)
			}
		}
		if old {
			// The messages of v0.2 that move to the default subscription keep
			// their IDs, and a program may use an ID as the key of the work a
			// message did. So the IDs of the table start 2³² past the last
			// ID v0.2 gave: none is one that v0.2 gave, or gives as long as
			// it runs beside this version, unless it publishes 4 billion
			// messages meanwhile. SQLite gives the next ID past the larger of
			// the sequence of the table and its largest ID. The sequence has
			// the name of the table as it was made, in any case of letters.
			if _, err := tx.ExecContext(ctx, `INSERT INTO main.sqlite_sequence (name, seq)
				SELECT ?1, max(coalesce((SELECT max(seq) FROM main.sqlite_sequence WHERE name = ?2 COLLATE NOCASE), 0),
					coalesce((SELECT max(id) FROM main.`+oldTable+`), 0)) + ?3`, table, oldTable, idGap); err != nil {
				return fmt.Errorf("queue: table %s: %w", table, err)
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	for t, want := range map[string][]string{table: messageColumns, subs: subColumns} {
		if err := q.checkColumns(ctx, t, want); err != nil {
			return err
		}
	}
	return nil
}

// checkColumns checks that table has the columns want.
func (q *Queue) checkColumns(ctx context.Context, table string, want []string) error {
	rows, err := q.db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?1, 'main')`, table)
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
	for _, c := range want {
		if !have[c] {
			return fmt.Errorf("queue: table %s is there and is not a table of a queue: it has no column %s", table, c)
		}
	}
	return nil
}

// declare declares the subscriptions names of the queue, in one
// transaction: all of them, or none when the queue would have more than
// maxSubscriptions. When they are the first of the queue, the messages of
// the default subscription that its handlers hold go to each of them in the
// same transaction, and handOver hands over the others after.
func (q *Queue) declare(ctx context.Context, names []string) error {
	have, err := q.subscriptions(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(names, func(s string) bool { return !slices.Contains(have, s) }) {
		return nil // nothing to write
	}
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	left := q.cleanSQL().left
	var added int64
	for _, s := range names {
		n, err := changed(tx.ExecContext(ctx, `INSERT INTO `+q.subs+` (queue, sub, declared_at) VALUES (?1, ?2, `+nowMS+`) ON CONFLICT DO NOTHING`, q.name, s))
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		added++
		// Unsubscribe removes the messages of a subscription with its
		// declaration, so only a write from outside the queue leaves
		// some: the subscription would hand out what was published before
		// it was declared.
		var have bool
		if err := tx.QueryRowContext(ctx, left, q.name, s).Scan(&have); err != nil {
			return err
		}
		if have {
			return fmt.Errorf("queue: queue %q has messages of subscription %q, which is not declared: Unsubscribe(%q) removes them", q.name, s, s)
		}
	}
	var total int64
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+q.subs+` WHERE queue = ?1`, q.name).Scan(&total); err != nil {
		return err
	}
	if total > maxSubscriptions {
		return fmt.Errorf("queue: queue %q would have %d subscriptions, and a queue has at most %d", q.name, total, maxSubscriptions)
	}
	if added > 0 && added == total {
		// The first: from now on a Consume of the default subscription
		// takes no message, and those its handlers hold go now, so that
		// what the handlers write then finds no row. Were one left to a
		// later batch, its handler could confirm it before, and the
		// subscriptions would never get it. They are as many as the
		// handlers held, not the messages that wait.
		s := q.handOverSQL()
		for _, state := range []int{stateTaken, stateDeadHeld} {
			if _, err := s.run(ctx, tx, q.name, state, -1); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// handOverSQL is the statements that hand the messages of the default
// subscription of queue ?1 in state ?2 to its named subscriptions, up to ?3
// of them (all with -1), in the order they would be handed out. copy gives
// each named subscription a row of each, with an ID of its own. One that
// waits or is held waits, due when it would have been. One held comes due
// as its hold ends, so that a subscription does not run it while a handler
// of the default subscription may still run it: the next renewal of that
// handler's Consume, before the hold ends, finds the message gone and
// cancels its context, what it then writes finds no row, and the
// subscriptions run the message again. One dead stays dead as it is: when
// it died, how many times it was taken, its error. drop deletes them,
// unless the queue has no named subscription, which copy then gave none of
// them to. left gives how many named subscriptions queue ?1 has, and
// whether its default subscription has messages to hand over.
type handOverSQL struct{ left, copy, drop string }

func (q *Queue) handOverSQL() handOverSQL {
	pick := `SELECT id FROM ` + q.table + ` WHERE queue = ?1 AND sub = '' AND state = ?2 ORDER BY run_at, id LIMIT ?3`
	return handOverSQL{
		left: `SELECT (SELECT count(*) FROM ` + q.subs + ` WHERE queue = ?1),
			EXISTS (SELECT 1 FROM ` + q.table + ` WHERE queue = ?1 AND sub = '' AND state IN (0, 1, 3, 4))`,
		copy: `INSERT INTO ` + q.table + `
				(queue, sub, state, run_at, body, dedup_key, published_at, attempt, error, dead_at, dead_attempt)
			SELECT m.queue, s.sub,
				CASE WHEN m.state IN (0, 1) THEN 0 ELSE 3 END,
				m.run_at, m.body, m.dedup_key, m.published_at,
				CASE WHEN m.state IN (0, 1) THEN 0 ELSE m.attempt END,
				CASE WHEN m.state IN (0, 1) THEN NULL ELSE m.error END,
				m.dead_at, m.dead_attempt
			FROM ` + q.table + ` AS m JOIN ` + q.subs + ` AS s ON s.queue = m.queue
			WHERE m.id IN (` + pick + `)
			ORDER BY m.run_at, m.id, s.sub`,
		drop: `DELETE FROM ` + q.table + ` WHERE id IN (` + pick + `) AND EXISTS (SELECT 1 FROM ` + q.subs + ` WHERE queue = ?1)`,
	}
}

// run hands over up to n messages of the default subscription of queue in
// state, in tx, and says how many.
func (s handOverSQL) run(ctx context.Context, tx *sql.Tx, queue string, state, n int) (int64, error) {
	if _, err := tx.ExecContext(ctx, s.copy, queue, state, n, queuehook.Wake{}); err != nil {
		return 0, err
	}
	return changed(tx.ExecContext(ctx, s.drop, queue, state, n))
}

// handOver hands the messages of the default subscription that are not
// handled to the named subscriptions of the queue, when it has some: once
// the queue got its first named subscriptions, New does it before it
// returns, and a round of cleanup when a New stopped before it was done.
// It hands over a batch at a time, each batch copied and deleted in one
// transaction: so other writes go on in between, and each message is
// handed over once, also when processes do it at once. The dead go first:
// Requeue makes one of them wait.
func (q *Queue) handOver(ctx context.Context) error {
	s := q.handOverSQL()
	rctx, cancel := context.WithTimeout(ctx, q.wait)
	var subs int
	var left bool
	err := q.db.QueryRowContext(rctx, s.left, q.name).Scan(&subs, &left)
	cancel()
	if err != nil || subs == 0 || !left {
		return err
	}
	// A batch copies a message for each subscription: so that it writes
	// about a batch of rows, it hands over fewer messages when there are
	// more.
	n := max(1, q.lim.batch/subs)
	for _, state := range []int{stateDead, stateDeadHeld, stateWaiting, stateTaken} {
		for {
			if h := handOverHook.Load(); h != nil {
				(*h)()
			}
			moved, err := q.handBatch(ctx, s, state, n)
			if err != nil {
				return err
			}
			if moved < int64(n) {
				break
			}
		}
	}
	return nil
}

// handBatch hands over up to n messages of the default subscription in
// state, in one transaction, and says how many.
func (q *Queue) handBatch(ctx context.Context, s handOverSQL, state, n int) (int64, error) {
	wctx, cancel := context.WithTimeout(ctx, q.wait)
	defer cancel()
	tx, err := q.db.BeginTx(wctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	moved, err := s.run(wctx, tx, q.name, state, n)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		if errors.Is(err, sql.ErrTxDone) && wctx.Err() != nil {
			// database/sql rolled the transaction back as wctx ended, and
			// says only that it is done.
			return 0, fmt.Errorf("%w: %w", wctx.Err(), err)
		}
		return 0, err
	}
	return moved, nil
}

// handOverHook, when set by a test, is called before each batch of a
// handover. A round of cleanup may call it in a goroutine of its own.
var handOverHook atomic.Pointer[func()]

// Unsubscribe removes the named subscription name of the queue, and its
// messages at once, those dead too. A message with a key keeps it for 24
// hours (Dedup). A message published from then on does not go to the
// subscription. A Consume of it fails, and one that runs returns an error
// that says so the next time it looks for messages, also when the
// subscription is declared again by then. The contexts of its handlers
// that run are cancelled at the next renewal of their holds, and what they
// write then finds no message. Once a queue has no named subscription
// left, its messages go to the default subscription again.
//
// The messages are removed a batch at a time while the subscription is
// still declared, so that other writes go on in between, and the last of
// them with the declaration. If Unsubscribe stops before that, as when ctx
// ends, the subscription is still declared, with the messages not removed
// yet: Unsubscribe again ends the work. While messages are published
// faster than it removes them, it goes on until ctx ends. A queue that
// does not have the subscription is left as it is, and Unsubscribe returns
// nil. So is a subscription removed and declared again while Unsubscribe
// runs, as by another Unsubscribe: the new one is not Unsubscribe's to
// remove.
func (q *Queue) Unsubscribe(ctx context.Context, name string) error {
	if name == "" {
		return errors.New("queue: Unsubscribe with no name: the default subscription cannot be removed")
	}
	// The declaration to remove, by when it was made: when the subscription
	// is removed and declared again as Unsubscribe runs, as by another
	// Unsubscribe, the new one is not Unsubscribe's to remove. NULL when the
	// subscription is not declared: then, unless a write from outside the
	// queue left messages of it, there is nothing to write, and Unsubscribe
	// does not wait for the write lock.
	s := q.cleanSQL()
	var at sql.NullInt64
	var left bool
	if err := q.db.QueryRowContext(ctx, `SELECT (SELECT declared_at FROM `+q.subs+` WHERE queue = ?1 AND sub = ?2), (`+s.left+`)`, q.name, name).Scan(&at, &left); err != nil {
		return err
	}
	if !at.Valid && !left {
		return nil
	}
	keep := q.lim.keepKey.Milliseconds()
	for {
		if err := q.batches(ctx, s.drop, q.name, name, keep, q.lim.batch, at); err != nil {
			return err
		}
		if !at.Valid {
			break
		}
		done, err := q.undeclare(ctx, name, keep, at.Int64)
		if err != nil {
			return err
		}
		if done {
			break
		}
	}
	return q.batches(ctx, s.sweep, q.name, name, time.Now().UnixMilli(), q.lim.batch)
}

// undeclareHook, when set by a test, is called before each transaction of
// Unsubscribe that removes the declaration.
var undeclareHook func()

// undeclare removes the declaration of the subscription name made at at,
// with its messages left, in one transaction: unless a batch or more are
// left, as when they are published faster than Unsubscribe removes them.
// Then it changes nothing and says it is not done, so that no transaction
// changes many rows: the writes of others would wait for it. It is done,
// and changes nothing, when the subscription has no declaration made at at
// any more.
//
// The transaction ends once the millisecond the declaration was made in
// has passed, and declare reads the time once it has the write lock: so the
// subscription declared again after it has a later declared_at.
func (q *Queue) undeclare(ctx context.Context, name string, keep, at int64) (done bool, err error) {
	if undeclareHook != nil {
		undeclareHook()
	}
	// The clock may also have gone back since: then it is not waited for.
	if d := time.UnixMilli(at + 1).Sub(time.Now()); d > 0 && d <= time.Millisecond {
		time.Sleep(d)
	}
	wctx, cancel := context.WithTimeout(ctx, q.wait)
	defer cancel()
	tx, err := q.db.BeginTx(wctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// The first statement writes: a deferred transaction takes the write
	// lock with it, and reads what is there then.
	n, err := changed(tx.ExecContext(wctx, q.cleanSQL().drop, q.name, name, keep, q.lim.batch, at))
	if err != nil || n >= int64(q.lim.batch) {
		return false, err
	}
	m, err := changed(tx.ExecContext(wctx, `DELETE FROM `+q.subs+` WHERE queue = ?1 AND sub = ?2 AND declared_at = ?3`, q.name, name, at))
	if err != nil || m == 0 {
		// Not declared at at any more: the drop above changed nothing.
		return err == nil, err
	}
	if err := tx.Commit(); err != nil {
		if errors.Is(err, sql.ErrTxDone) && wctx.Err() != nil {
			// database/sql rolled the transaction back as wctx ended, and
			// says only that it is done.
			return false, fmt.Errorf("%w: %w", wctx.Err(), err)
		}
		return false, err
	}
	return true, nil
}

// checkSub checks that the queue, whose named subscriptions are subs, has
// the subscription sub when named, or else the default one: Sub must name a
// subscription declared, and is needed once there is one.
func (q *Queue) checkSub(subs []string, named bool, sub string) error {
	switch {
	case named && sub == "":
		return errors.New("queue: Sub with no name")
	case named && !slices.Contains(subs, sub):
		have := "none"
		if len(subs) > 0 {
			have = strings.Join(subs, ", ")
		}
		return fmt.Errorf("queue: queue %q has no subscription %q: it has %s", q.name, sub, have)
	case !named && len(subs) > 0:
		return fmt.Errorf("queue: queue %q has named subscriptions, give one with Sub: %s", q.name, strings.Join(subs, ", "))
	}
	return nil
}

// subscriptions gives the named subscriptions of the queue.
func (q *Queue) subscriptions(ctx context.Context) ([]string, error) {
	rows, err := q.db.QueryContext(ctx, `SELECT sub FROM `+q.subs+` WHERE queue = ?1 ORDER BY sub`, q.name)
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

// Message is a message as a handler gets it.
type Message struct {
	// ID is the same each time the message is handed out to its
	// subscription, and no other row of the table ever has it. Each
	// subscription has a copy of a message with an ID of its own. When a
	// queue gets its first named subscriptions, the messages of the default
	// subscription that wait or are held go to each of them with new IDs:
	// one that a handler of the default subscription ran may come again
	// under another ID. A message of queue v0.2 moved to the default
	// subscription keeps the ID v0.2 gave it.
	ID   int64
	Body []byte
	// Attempt is how many times the message was taken for its
	// subscription, this time with them: 1 the first time. A take that
	// RetryIn or a shutdown gave back does not count. For a Consume with
	// Dead, it is how many times the message was taken since it died.
	Attempt int
	// PublishedAt is when the message was published, to the millisecond.
	PublishedAt time.Time
	// Error is the error of the attempt before, "" the first time. For a
	// Consume with Dead, it is why the message died, each time.
	Error string
	// DeadAt is when the message died, for a Consume with Dead, to the
	// millisecond. It is the zero time for the others.
	DeadAt time.Time
}
