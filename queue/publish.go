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
	"time"

	"github.com/liustack/sqlite/internal/csqlite"
	"github.com/liustack/sqlite/internal/queuehook"
)

// maxBody is the most bytes the body of a message has: 1 MiB.
const maxBody = 1 << 20

type publishConfig struct {
	// due gives when the message may be handed out, from the time it is
	// published. nil is then.
	due   func(now time.Time) time.Time
	key   string
	keyed bool
}

// PublishOption is an option of Publish and PublishTx.
type PublishOption func(*publishConfig)

// Delay keeps the message from being handed out until d has passed. Of
// Delay and At, the last given counts.
func Delay(d time.Duration) PublishOption {
	return func(c *publishConfig) { c.due = func(now time.Time) time.Time { return now.Add(d) } }
}

// At keeps the message from being handed out until t. A time that passed is
// now. Of Delay and At, the last given counts.
func At(t time.Time) PublishOption {
	return func(c *publishConfig) { c.due = func(time.Time) time.Time { return t } }
}

// Dedup gives the message a key, which lets one message of the queue in:
// a Publish with a key the queue has does nothing and returns nil. The
// queue has the key from the time the message is published until 24 hours
// after no subscription has it to handle any more (it was handled, or its
// subscription was removed, or it was dead and deleted). To run a message
// that died again, requeue it: do not publish it again.
func Dedup(key string) PublishOption {
	return func(c *publishConfig) { c.key, c.keyed = key, true }
}

// statement gives the statement that publishes body, and its arguments,
// the last of which tells the driver that a queue waits for the write.
func (q *Queue) statement(body []byte, opts []PublishOption) (query string, args []any, err error) {
	if q.cdc != nil {
		return "", nil, fmt.Errorf("queue: queue %q has the changes of a table, which its triggers write (package cdc): a program does not publish to it", q.name)
	}
	if len(body) > maxBody {
		return "", nil, fmt.Errorf("queue: the body is %d bytes, and the limit is 1 MiB: keep large data in a table of your own, written in the transaction you publish with PublishTx, and put the ID of its row in the message", len(body))
	}
	var c publishConfig
	for _, o := range opts {
		o(&c)
	}
	if c.keyed && c.key == "" {
		return "", nil, errors.New("queue: Dedup with an empty key")
	}
	if body == nil {
		body = []byte{} // nil would be NULL
	}
	now := time.Now()
	at := now
	if c.due != nil {
		at = c.due(now)
	}
	args = []any{q.name, runAt(now, at), body, now.UnixMilli()}
	query = q.publish
	if c.keyed {
		query = q.publishKey
		args = append(args, c.key, q.lim.keepKey.Milliseconds())
	}
	return query, append(args, queuehook.Wake{}), nil
}

// runAt is the run_at of a message published at now that may be handed out
// from at on. The table keeps milliseconds, so the time is rounded up:
// rounded down, the message could come up to a millisecond early. A time
// that passed is now: a message is not handed out before older ones that
// came due, nor taken for one that waited long.
func runAt(now, at time.Time) int64 {
	if !at.After(now) {
		return now.UnixMilli()
	}
	return at.Add(time.Millisecond - 1).UnixMilli()
}

// whyWait is what Publish says when it waited for the database: another writer
// held it, or Publish was called inside a transaction and waited for that
// transaction.
const whyWait = "another writer, of this process or another, was writing, or Publish was called inside a transaction: there use PublishTx, as Publish runs outside the transaction and waits for it to end"

// Publish adds a message to the queue, for each of its subscriptions, or
// for the default subscription when it has none. When Publish returns
// nil, the message is committed, as durable as any write of the database.
//
// Publish writes outside any transaction, so that the driver can commit it
// with the writes of other goroutines. Inside a transaction of the program
// use PublishTx: Publish would wait for that transaction to end. It waits
// for a connection and the write lock up to the busy timeout of the
// database (5 seconds unless the DSN sets busy_timeout), and fails then.
// With a busy timeout of 0 it does not wait for the write lock, and waits
// up to 5 seconds for a connection.
func (q *Queue) Publish(ctx context.Context, body []byte, opts ...PublishOption) error {
	q.startClean()
	query, args, err := q.statement(body, opts)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, q.wait)
	defer cancel()
	_, err = q.exec(wctx, query, args...)
	var e interface{ Code() int }
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil && errors.Is(err, ctx.Err()):
		return fmt.Errorf("queue: Publish stopped waiting for a connection and the write lock (%s): %w", whyWait, err)
	case wctx.Err() != nil && errors.Is(err, wctx.Err()):
		// The wait of Publish, not the caller's context, ended.
		return q.waitedError("Publish")
	case errors.As(err, &e) && e.Code() == 5: // SQLITE_BUSY
		return fmt.Errorf("queue: Publish waited for the write lock (%s): %w", whyWait, err)
	}
	return err
}

// PublishTx adds a message to the queue as Publish does, in tx, a
// transaction of the database of the queue: the message is there once tx
// commits, with what else tx wrote, and never if tx is rolled back.
func (q *Queue) PublishTx(ctx context.Context, tx *sql.Tx, body []byte, opts ...PublishOption) error {
	if tx == nil {
		return errors.New("queue: PublishTx with no transaction")
	}
	q.startClean()
	query, args, err := q.statement(body, opts)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, query, args...)
	return err
}

// abortRollback is SQLITE_ABORT_ROLLBACK, as the driver's error gives it
// with ExtendedCode.
const abortRollback = 4 | 2<<8

// An execer runs statements: the database, or a connection of its pool.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// exec runs a statement of the queue's own on the database, not in a
// transaction of the caller, with the caller's context: the one of Publish.
func (q *Queue) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return q.execOn(ctx, q.db, query, args...)
}

// execOn runs a statement of the queue's own on ex, not in a transaction of
// the caller. Group commit may run it in a batch with the writes of other
// callers, and when one of those ends the batch (its caller left as it ran,
// say), every write of the batch is rolled back and the others are
// answered SQLITE_ABORT_ROLLBACK: whether to run them again is theirs to
// say. A statement of the queue does the same whenever it runs, so it runs
// again, once, this time in a transaction of its own: a transaction is in
// no batch, so no other caller can end it, and a program whose writes are
// cut short again and again cannot keep the queue from its turn. Nothing
// else gives that code to a statement that is not in a transaction. The
// result is that of the run again: its RowsAffected and LastInsertId.
//
// Running it again does nothing twice. The driver answers
// SQLITE_ABORT_ROLLBACK only to the statements that ran in the batch
// before the one that ended it, and all they did is rolled back. A
// statement of the queue calls no Go function but those of the program,
// such as SQLite's clock replaced with sqlite.WithFunction, or called from
// a trigger of the program on the table. One not marked Innocuous may
// have side effects: the batch commits right after the statement that
// calls it, which then never gets SQLITE_ABORT_ROLLBACK. One marked
// Innocuous has none. That rule of the driver is held by its tests
// TestMergeSideEffectsRunOnce and TestMergeSideEffectsFromAnywhere.
func (q *Queue) execOn(ctx context.Context, ex execer, query string, args ...any) (sql.Result, error) {
	res, err := ex.ExecContext(ctx, query, args...)
	var e interface{ ExtendedCode() int }
	if err == nil || !errors.As(err, &e) || e.ExtendedCode() != abortRollback {
		return res, err
	}
	return q.rerun(ctx, ex, query, args...)
}

// write runs a statement of the queue's own that writes, as exec does,
// with the context of stmtCtx.
func (q *Queue) write(ctx context.Context, query string, args ...any) (sql.Result, error) {
	sctx, cancel := q.stmtCtx(ctx)
	defer cancel()
	return q.execOn(sctx, q.db, query, args...)
}

// stmtCtx is the context of a statement of the queue that writes. It waits
// for a connection, the write lock and its turn in a batch of group commit
// up to q.wait, and until ctx ends: then the statement does not run, and
// fails. Once the statement started, nothing ends it, not ctx, not q.wait
// (queuehook.NoInterrupt): the driver may run it in one transaction with
// the writes of other callers, and an interrupt of it would roll back the
// whole transaction, the others failing with SQLITE_ABORT_ROLLBACK. A
// statement of the queue is short. But a Go function of the program that
// it calls (SQLite's clock replaced with sqlite.WithFunction), and that
// does not return, keeps it waiting, and Consume, which waits for its
// writes as it stops, with it.
func (q *Queue) stmtCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, q.wait)
	return queuehook.NoInterrupt(ctx), cancel
}

// maxBadConn is how many connections onConn tries, as database/sql does.
const maxBadConn = 3

// onConn calls f with a connection of the pool, which it waits for up to
// q.wait, or until ctx ends, and a context that never ends: database/sql
// closes the rows of a query once its context ends, and a renewal reads
// the rows of what it wrote. When f fails with driver.ErrBadConn, which
// the driver gives only for a statement that did not run, f runs again on
// another connection, up to maxBadConn in all: what database/sql does for
// a statement on the database, and not for one on a connection.
func (q *Queue) onConn(ctx context.Context, f func(context.Context, *sql.Conn) error) error {
	for try := 1; ; try++ {
		err := q.withConn(ctx, f)
		if !errors.Is(err, driver.ErrBadConn) || try == maxBadConn {
			return err
		}
	}
}

// withConn calls f with a connection of the pool, as onConn does, once. The
// connection goes back to the pool also when f panics.
func (q *Queue) withConn(ctx context.Context, f func(context.Context, *sql.Conn) error) error {
	wctx, cancel := context.WithTimeout(ctx, q.wait)
	c, err := q.db.Conn(wctx)
	cancel()
	if err != nil {
		return err
	}
	defer c.Close()
	return f(context.WithoutCancel(ctx), c)
}

// rerunHook, when set by a test, is called with the transaction of a
// statement that runs again, before it commits.
var rerunHook func(*sql.Tx)

// rerun runs a statement of the queue again, in a transaction of its own.
func (q *Queue) rerun(ctx context.Context, ex execer, query string, args ...any) (sql.Result, error) {
	tx, err := ex.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		tx.Rollback()
		return nil, err
	}
	if rerunHook != nil {
		rerunHook(tx)
	}
	err = tx.Commit()
	if errors.Is(err, sql.ErrTxDone) && ctx.Err() != nil {
		// database/sql rolled the transaction back as ctx ended, and says
		// only that it is done.
		return nil, fmt.Errorf("%w: %w", ctx.Err(), err)
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

// busyWait is SQLITE_BUSY, the code the driver gives for a write that
// waited for the write lock and did not get it.
const busyWait = 5

// waitedError is the error of a call of the queue that waited q.wait for a
// connection and the write lock and gave up. It is the same overload as a
// write the busy timeout of SQLite ended, so it matches the same check, a
// *sqlite.Error with the code sqlite.BUSY, and keeps its words for people.
func (q *Queue) waitedError(op string) error {
	return fmt.Errorf("queue: %s waited %v for a connection and the write lock (%s): %w",
		op, q.wait, whyWait, csqlite.NewError(busyWait, "database is locked", nil))
}
