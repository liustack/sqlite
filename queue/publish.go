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
	"time"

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
		if q.lookV02.Load() {
			query = q.publishKeyV02
		}
		args = append(args, c.key)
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

// inTx is what Publish says when it waited for the database: in a
// transaction, it would wait for that transaction.
const inTx = "inside a transaction, use PublishTx with it: Publish runs outside the transaction and waits for it to end"

// Publish adds a message to the queue: one for each of its subscriptions,
// or for the default subscription when it has none. When Publish returns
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
	if err != nil && q.v02Gone(wctx, q.db, query, err) {
		_, err = q.exec(wctx, q.publishKey, args...)
	}
	var e interface{ Code() int }
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil && errors.Is(err, ctx.Err()):
		return fmt.Errorf("queue: Publish stopped waiting for a connection and the write lock (%s): %w", inTx, err)
	case wctx.Err() != nil && errors.Is(err, wctx.Err()):
		// The wait of Publish, not the caller's context, ended.
		return fmt.Errorf("queue: Publish waited %v for a connection and the write lock (%s)", q.wait, inTx)
	case errors.As(err, &e) && e.Code() == 5: // SQLITE_BUSY
		return fmt.Errorf("queue: Publish waited for the write lock (%s): %w", inTx, err)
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
	if err != nil && q.v02Gone(ctx, tx, query, err) {
		// The statement could not be prepared, so it left tx as it was.
		_, err = tx.ExecContext(ctx, q.publishKey, args...)
	}
	return err
}

// v02Gone says that query, a statement of Publish, failed with err as it
// looks in the table of v0.2 and that table is gone, as a program drops it
// once no process of v0.2 runs: then Publish looks in it no more, and the
// caller runs the statement that does not. db is what query ran on.
func (q *Queue) v02Gone(ctx context.Context, db querier, query string, err error) bool {
	var e interface{ Code() int }
	if query != q.publishKeyV02 || !errors.As(err, &e) || e.Code() != 1 { // SQLITE_ERROR
		return false
	}
	var old bool
	if db.QueryRowContext(ctx, isOldSQL, oldTable).Scan(&old) != nil || old {
		// Not that, or not known: err is what Publish says.
		return false
	}
	q.lookV02.Store(false)
	return true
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
	return q.rerun(ctx, query, args...)
}

// rerunHook, when set by a test, is called with the transaction of a
// statement that runs again, before it commits.
var rerunHook func(*sql.Tx)

// rerun runs a statement of the queue again, in a transaction of its own.
func (q *Queue) rerun(ctx context.Context, query string, args ...any) (sql.Result, error) {
	tx, err := q.db.BeginTx(ctx, nil)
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
