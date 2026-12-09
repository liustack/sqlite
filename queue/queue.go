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
	"github.com/liustack/sqlite/internal/queuewatch"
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

// The states of a delivery, a message for one subscription, as the column
// state of the table of deliveries has them. A dead message is handed out
// to a Consume with Dead as a live one is to the others, and is given up
// with run_at never. A delivery handled is deleted.
const (
	stateWaiting  = 0 // to be handed out from run_at on
	stateTaken    = 1 // handed out, until run_at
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
	// table is the table of messages, each once, deliveries the table of
	// the deliveries, a row for each message and subscription that has it
	// to handle, subs the table of subscriptions, keys the table of the
	// keys kept after their messages, and queues the table of the queues,
	// each named with their database: a temporary table of the same name on
	// a connection would be found first.
	table, deliveries, subs, keys, queues string

	sig *queuehook.Signal
	// reg is the queue as the driver holds it for sqlite.Stats: each round
	// of cleanup gives it the messages it counted (count).
	reg *queuehook.Queue
	// wait is how long Publish waits for a connection and the write lock,
	// the two together: the busy timeout of the database, or noBusyWait.
	wait time.Duration

	// The statements of Publish, with the names of the tables in them:
	// without a key and with one.
	publish, publishKey string

	lim limits
	// watch is set for a queue of package watcher (watch.go).
	watch *queuewatch.Config
	cl    *cleaner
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
	// it is dead. stale and maxDead are 0 for a queue of package watcher,
	// which has neither limit.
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
	// watch, given by package watcher, makes the queue one of its own.
	watch *queuewatch.Config
}

// Option is an option of New.
type Option func(*config)

// Table names the table the queue keeps its messages in: letters, digits
// and underscores. The queue also keeps tables of that name with
// "_deliveries", "_subs", "_keys" and "_queues" after it. The queues of one
// table share them. If not given, the table is _liustack_queue.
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
// use, and declares the subscriptions given. Names that start with
// "watcher:" are kept for package watcher.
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
	case strings.HasPrefix(name, queuewatch.Prefix) && c.watch == nil:
		return nil, fmt.Errorf("queue: queue %q: names that start with %q are kept for package watcher", name, queuewatch.Prefix)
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
	if c.watch != nil {
		watchLimits(&c.lim, c.watch)
	}
	m := "main." + c.table
	q := &Queue{db: db, name: name, table: m, deliveries: m + "_deliveries", subs: m + "_subs", keys: m + "_keys", queues: m + "_queues",
		lim: c.lim, watch: c.watch}
	if err := q.signal(ctx); err != nil {
		return nil, err
	}
	if err := q.setUp(ctx, c.table); err != nil {
		return nil, err
	}
	if err := q.addQueue(ctx, c.table); err != nil {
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
	// The trigger _fanout gives the message a delivery for each
	// subscription the queue has as it is published.
	q.publish = `INSERT INTO ` + q.table + ` (queue, run_at, body, published_at) VALUES (?1, ?2, ?3, ?4)`
	// The key is taken while a message with it has a subscription to handle
	// it (key_freed 0), and then in the table of keys for ?6 ms from when
	// it was freed. It is kept no more by the time the write runs, not the
	// time Publish began to wait for it.
	q.publishKey = `INSERT INTO ` + q.table + ` (queue, run_at, body, published_at, dedup_key)
		SELECT ?1, ?2, ?3, ?4, ?5
		WHERE NOT EXISTS (SELECT 1 FROM ` + q.table + ` WHERE queue = ?1 AND dedup_key = ?5 AND key_freed = 0)
			AND NOT EXISTS (SELECT 1 FROM ` + q.keys + ` WHERE queue = ?1 AND dedup_key = ?5 AND freed_at > ` + nowMS + ` - ?6)`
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
	switch {
	case errors.Is(err, queuehook.ErrRuled), errors.Is(err, queuehook.ErrTriggerDepth):
		return fmt.Errorf("queue: %w", err)
	case err != nil:
		return fmt.Errorf("queue: %w: a queue needs a database file opened with github.com/liustack/sqlite", err)
	}
	return nil
}

// The columns of the tables, for New to tell the tables of a queue from
// others of the same names, by the name after that of the table of messages.
var columnsOf = map[string][]string{
	"":            {"id", "queue", "dedup_key", "key_freed", "published_at", "run_at", "nonce", "body"},
	"_deliveries": {"msg", "sub", "queue", "state", "run_at", "attempt", "token", "error", "dead_at", "dead_attempt"},
	"_subs":       {"queue", "sub", "declared_at"},
	"_keys":       {"queue", "dedup_key", "freed_at"},
	"_queues":     {"queue", "retain", "no_default", "trimmed_to", "trim_from"},
}

// schema gives the statements that make the tables of the queues of table,
// the table of messages, with their indexes and triggers, and the names of
// what they make by type.
//
// A message is in the table of messages once, and has a delivery, a row of
// table_deliveries, for each subscription that has it to handle: the
// default one (”), or each named one. Each delivery has the state of the
// message for its subscription. Four triggers keep the two tables in step,
// whoever writes them:
//
//   - _fanout gives a message published a delivery for each named
//     subscription of its queue, or for the default one when it has none.
//   - _done deletes a message once its last delivery is deleted, unless its
//     queue keeps messages (retain, always 0 for now), and then marks the
//     key of a message it kept freed (key_freed).
//   - _keyfreed puts a key marked freed in table_keys, where it is kept for
//     keepKey from then on.
//   - _gone deletes the deliveries of a message deleted, by whatever
//     statement, frees its key, and notes the largest ID deleted of a queue
//     that keeps messages (trimmed_to). Its WHEN skips it when it has none
//     of these to do, as after the last ack of a message without a key: the
//     DELETE of the deliveries would build a temporary B-tree for nothing.
//
// _gone deletes deliveries, which fires _done, whose DELETE of the message
// then finds it gone: the triggers nest two deep. The writes of the triggers
// have no conflict clause of their own but OR REPLACE on table_keys: no
// trigger is on that table.
//
// The indexes:
//
//   - _log finds the messages of a queue by ID.
//   - _key finds a message with a key that no subscription has handled yet,
//     for Publish to know whether the key is taken in the queue.
//   - _due finds the deliveries of a subscription by state and run_at:
//     those to hand out, oldest first (with the msg the index ends with),
//     when the next comes due, the hold that ends first, and those to clean
//     up.
//   - _dead has the dead deliveries only, by subscription and when they
//     died: to count them, list them, and delete the oldest. A delivery is
//     dead when dead_at is set.
//   - _freed finds the keys of a queue by when they were freed, for cleanup
//     to delete those kept long enough.
func schema(table string) (stmts []string, names map[string][]string) {
	d, s, k, qs := table+"_deliveries", table+"_subs", table+"_keys", table+"_queues"
	names = map[string][]string{
		"table":   {table, d, s, k, qs},
		"index":   {table + "_log", table + "_key", table + "_due", table + "_dead", table + "_freed"},
		"trigger": {table + "_fanout", table + "_done", table + "_gone", table + "_keyfreed"},
	}
	stmts = []string{
		`CREATE TABLE IF NOT EXISTS main.` + table + ` (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			queue        TEXT    NOT NULL,
			dedup_key    TEXT,
			key_freed    INTEGER NOT NULL DEFAULT 0,
			published_at INTEGER NOT NULL,
			run_at       INTEGER NOT NULL,
			nonce        INTEGER NOT NULL DEFAULT (random()),
			body         BLOB    NOT NULL
		) STRICT`,
		`CREATE TABLE IF NOT EXISTS main.` + d + ` (
			msg          INTEGER NOT NULL,
			sub          TEXT    NOT NULL,
			queue        TEXT    NOT NULL,
			state        INTEGER NOT NULL,
			run_at       INTEGER NOT NULL,
			attempt      INTEGER NOT NULL DEFAULT 0,
			token        INTEGER NOT NULL DEFAULT 0,
			error        TEXT,
			dead_at      INTEGER,
			dead_attempt INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (msg, sub)
		) STRICT, WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS main.` + s + ` (
			queue       TEXT    NOT NULL,
			sub         TEXT    NOT NULL,
			declared_at INTEGER NOT NULL,
			PRIMARY KEY (queue, sub)
		) STRICT, WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS main.` + k + ` (
			queue     TEXT    NOT NULL,
			dedup_key TEXT    NOT NULL,
			freed_at  INTEGER NOT NULL,
			PRIMARY KEY (queue, dedup_key)
		) STRICT, WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS main.` + qs + ` (
			queue      TEXT    NOT NULL PRIMARY KEY,
			retain     INTEGER NOT NULL DEFAULT 0,
			no_default INTEGER NOT NULL DEFAULT 0,
			trimmed_to INTEGER NOT NULL DEFAULT 0,
			trim_from  INTEGER NOT NULL DEFAULT 0
		) STRICT, WITHOUT ROWID`,
		// The tables first: setUp checks their columns before it adds the
		// rest.
		`CREATE INDEX IF NOT EXISTS main.` + table + `_log ON ` + table + `(queue, id)`,
		`CREATE INDEX IF NOT EXISTS main.` + table + `_key ON ` + table + `(queue, dedup_key) WHERE dedup_key IS NOT NULL AND key_freed = 0`,
		`CREATE INDEX IF NOT EXISTS main.` + table + `_due ON ` + d + `(queue, sub, state, run_at)`,
		`CREATE INDEX IF NOT EXISTS main.` + table + `_dead ON ` + d + `(queue, sub, dead_at) WHERE dead_at IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS main.` + table + `_freed ON ` + k + `(queue, freed_at)`,
		// In a trigger of main, the tables named are those of main.
		`CREATE TRIGGER IF NOT EXISTS main.` + table + `_fanout AFTER INSERT ON ` + table + ` BEGIN
			INSERT INTO ` + d + ` (msg, sub, queue, state, run_at)
			SELECT NEW.id, sub, NEW.queue, 0, NEW.run_at FROM (
				SELECT sub FROM ` + s + ` WHERE queue = NEW.queue
				UNION ALL
				SELECT '' WHERE NOT EXISTS (SELECT 1 FROM ` + s + ` WHERE queue = NEW.queue)
					AND NOT EXISTS (SELECT 1 FROM ` + qs + ` WHERE queue = NEW.queue AND no_default));
		END`,
		`CREATE TRIGGER IF NOT EXISTS main.` + table + `_done AFTER DELETE ON ` + d + `
		WHEN NOT EXISTS (SELECT 1 FROM ` + d + ` WHERE msg = OLD.msg) BEGIN
			DELETE FROM ` + table + ` WHERE id = OLD.msg AND NOT EXISTS (
				SELECT 1 FROM ` + qs + ` WHERE queue = OLD.queue AND retain > 0 AND OLD.msg >= trim_from);
			UPDATE ` + table + ` SET key_freed = 1 WHERE id = OLD.msg AND dedup_key IS NOT NULL AND key_freed = 0;
		END`,
		`CREATE TRIGGER IF NOT EXISTS main.` + table + `_keyfreed AFTER UPDATE OF key_freed ON ` + table + `
		WHEN OLD.key_freed = 0 AND NEW.key_freed <> 0 AND OLD.dedup_key IS NOT NULL BEGIN
			INSERT OR REPLACE INTO ` + k + ` (queue, dedup_key, freed_at) VALUES (OLD.queue, OLD.dedup_key, ` + nowMS + `);
		END`,
		`CREATE TRIGGER IF NOT EXISTS main.` + table + `_gone AFTER DELETE ON ` + table + `
		WHEN EXISTS (SELECT 1 FROM ` + d + ` WHERE msg = OLD.id)
			OR OLD.dedup_key IS NOT NULL AND OLD.key_freed = 0
			OR EXISTS (SELECT 1 FROM ` + qs + ` WHERE queue = OLD.queue AND retain > 0 AND trimmed_to < OLD.id) BEGIN
			DELETE FROM ` + d + ` WHERE msg = OLD.id;
			INSERT OR REPLACE INTO ` + k + ` (queue, dedup_key, freed_at)
				SELECT OLD.queue, OLD.dedup_key, ` + nowMS + ` WHERE OLD.dedup_key IS NOT NULL AND OLD.key_freed = 0;
			UPDATE ` + qs + ` SET trimmed_to = OLD.id
				WHERE queue = OLD.queue AND retain > 0 AND trimmed_to < OLD.id;
		END`,
	}
	return stmts, names
}

// setUp makes the tables of the queue, their indexes and triggers if they
// are not there, and checks that tables of those names are the queue's.
// table is the name of the table of messages.
func (q *Queue) setUp(ctx context.Context, table string) error {
	stmts, names := schema(table)
	var pairs []string
	var args []any
	for typ, ns := range names {
		for _, n := range ns {
			pairs = append(pairs, "(?, ?)")
			args = append(args, typ, n)
		}
	}
	var have int
	if err := q.db.QueryRowContext(ctx, `SELECT count(*) FROM main.sqlite_schema
		WHERE (type, name) IN (VALUES `+strings.Join(pairs, ", ")+`)`, args...).Scan(&have); err != nil {
		return err
	}
	if have == len(pairs) {
		return checkTables(ctx, q.db, table)
	}
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, s := range stmts {
		if i == len(names["table"]) {
			// A table of a name the queue uses that is not the queue's
			// gets no index or trigger.
			if err := checkTables(ctx, tx, table); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("queue: table %s: %w", table, err)
		}
	}
	return tx.Commit()
}

// A querier runs queries: the database, or a transaction of it.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// checkTables checks that the tables of the queues of table have the
// columns of the queue's.
func checkTables(ctx context.Context, db querier, table string) error {
	for suffix, want := range columnsOf {
		if err := checkColumns(ctx, db, table+suffix, want); err != nil {
			return err
		}
	}
	return nil
}

// checkColumns checks that table has the columns want.
func checkColumns(ctx context.Context, db querier, table string, want []string) error {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?1, 'main')`, table)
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

// addQueue adds the row of the queue to the table of queues, unless it is
// there. Its trimmed_to is the largest ID the table of messages ever gave
// then: a reader by position never reads a message from before the row.
// table is the name of the table of messages.
func (q *Queue) addQueue(ctx context.Context, table string) error {
	var there bool
	if err := q.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+q.queues+` WHERE queue = ?1)`, q.name).Scan(&there); err != nil || there {
		return err
	}
	_, err := q.db.ExecContext(ctx, `INSERT INTO `+q.queues+` (queue, trimmed_to)
		VALUES (?1, coalesce((SELECT seq FROM main.sqlite_sequence WHERE name = ?2 COLLATE NOCASE), 0))
		ON CONFLICT DO NOTHING`, q.name, table)
	return err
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
// each named subscription a delivery of each, of the same message: the body
// stays where it is, once. One that waits or is held waits, due when it
// would have been. One held comes due as its hold ends, so that a
// subscription does not run it while a handler of the default subscription
// may still run it: the next renewal of that handler's Consume, before the
// hold ends, finds the delivery gone and cancels its context, what it then
// writes finds no row, and the subscriptions run the message again. One
// dead stays dead as it is: when it died, how many times it was taken, its
// error. A subscription that has a delivery of the message already, as one
// a write from outside the queue made, keeps it. drop deletes the
// deliveries of the default subscription, unless the queue has no named
// subscription, which copy then gave none of them to: their messages stay,
// as the named deliveries are there. left gives how many named
// subscriptions queue ?1 has, and whether its default subscription has
// messages to hand over.
type handOverSQL struct{ left, copy, drop string }

func (q *Queue) handOverSQL() handOverSQL {
	d := q.deliveries
	pick := `SELECT msg FROM ` + d + ` WHERE queue = ?1 AND sub = '' AND state = ?2 ORDER BY run_at, msg LIMIT ?3`
	return handOverSQL{
		left: `SELECT (SELECT count(*) FROM ` + q.subs + ` WHERE queue = ?1),
			EXISTS (SELECT 1 FROM ` + d + ` WHERE queue = ?1 AND sub = '')`,
		// The WHERE is there also so that SQLite reads ON CONFLICT as the
		// clause of the INSERT, not of the join.
		copy: `INSERT INTO ` + d + ` (msg, sub, queue, state, run_at, attempt, error, dead_at, dead_attempt)
			SELECT m.msg, s.sub, m.queue,
				CASE WHEN m.state IN (0, 1) THEN 0 ELSE 3 END,
				m.run_at,
				CASE WHEN m.state IN (0, 1) THEN 0 ELSE m.attempt END,
				CASE WHEN m.state IN (0, 1) THEN NULL ELSE m.error END,
				m.dead_at, m.dead_attempt
			FROM ` + d + ` AS m JOIN ` + q.subs + ` AS s ON s.queue = m.queue
			WHERE m.sub = '' AND m.msg IN (` + pick + `)
			ORDER BY m.run_at, m.msg, s.sub
			ON CONFLICT DO NOTHING`,
		drop: `DELETE FROM ` + d + ` WHERE sub = '' AND msg IN (` + pick + `) AND EXISTS (SELECT 1 FROM ` + q.subs + ` WHERE queue = ?1)`,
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
	for {
		if err := q.batches(ctx, s.drop, q.name, name, q.lim.batch, at); err != nil {
			return q.unsubscribeError(ctx, err)
		}
		if !at.Valid {
			break
		}
		done, err := q.undeclare(ctx, name, at.Int64)
		if err != nil {
			return q.unsubscribeError(ctx, err)
		}
		if done {
			break
		}
	}
	return nil
}

// unsubscribeError is err, the error of a step of Unsubscribe, unless the wait
// of the queue ran out: a step waits up to q.wait and the caller's context ends
// it too, so a deadline error while ctx is still live is the wait of the
// queue, and gets the error of waitedError.
func (q *Queue) unsubscribeError(ctx context.Context, err error) error {
	if err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return q.waitedError("Unsubscribe")
	}
	return err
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
func (q *Queue) undeclare(ctx context.Context, name string, at int64) (done bool, err error) {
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
	n, err := changed(tx.ExecContext(wctx, q.cleanSQL().drop, q.name, name, q.lim.batch, at))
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
	// ID is the ID of the message, the same each time it is handed out, and
	// no other message of the table ever has it. The message is stored once:
	// each subscription that has it gets it with the same ID, also when a
	// queue gets its first named subscriptions and the messages of the
	// default subscription go to each of them.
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
