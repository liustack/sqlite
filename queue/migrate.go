// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/liustack/sqlite/internal/queuehook"
)

// oldTable is the table of queue v0.2 when New was given no Table. The
// messages a queue has there move to its table (migrate).
//
// A row of it is a message in state 0 (waiting from run_at on), 1 (taken
// by a Pop until run_at), 2 (confirmed, kept for its key until run_at) or
// 3 (dead). The columns: id, queue, body, state, run_at, attempt (the takes
// not confirmed), token, dedup_key, error, created_at (when it was pushed)
// and ended_at.
const oldTable = "liustack_queue"

// idGap is how far past the last ID of the table of v0.2 the IDs of the
// default table start, when it is made beside it (setUp).
const idGap = 1 << 32

// markAt is the run_at of a row that the move leaves in the table of v0.2
// to hold the key of a message there, a mark: so that v0.2, whose unique
// index on (queue, dedup_key) finds it, does not let in another message
// with the key while the queue has it. A mark is in state 2 (confirmed,
// kept for its key until run_at): no statement of v0.2 takes a row in
// state 2, gives it back or confirms it, and v0.2 deletes one once its
// run_at passed, which this one never does. v0.2 kept a key for 7 days, so
// no row of its own has this run_at.
const markAt = math.MaxInt64

// migrateSQL is the statements that move the messages of queue ?1 from the
// table of v0.2.
type migrateSQL struct {
	pick, move, drop, mark, marks, unmark string
}

// isOldSQL says whether the table ?1 is a table of queue v0.2: it has the
// columns of v0.2 and not those of this version. It reads the schema only.
const isOldSQL = `SELECT coalesce(sum(name IN ('created_at', 'ended_at')), 0) = 2 AND coalesce(sum(name = 'sub'), 0) = 0
	FROM pragma_table_info(?1, 'main')`

func (q *Queue) migrateSQL() migrateSQL {
	o := "main." + oldTable
	// The messages of v0.2 in state ?2 due by ?3: the first ?4 by when they
	// came due, read in the index of v0.2 on (queue, state, run_at). The
	// marks are past any ?3 (moveBatch).
	pick := `SELECT id FROM ` + o + ` WHERE queue = ?1 AND state = ?2 AND run_at <= ?3 ORDER BY run_at, id LIMIT ?4`
	mark := `state = 2 AND run_at = ` + strconv.FormatInt(markAt, 10)
	// The queue holds the key of the row o: a row has it, but one kept for
	// it no more.
	held := `EXISTS (SELECT 1 FROM ` + q.table + ` WHERE queue = ?1 AND dedup_key = o.dedup_key AND NOT (state = 2 AND run_at <= ` + nowMS + `))`
	ids := `SELECT value FROM json_each(?2)`
	// A message copied to the default subscription keeps its ID, unless the
	// table has it, as when the table of v0.2 was made again: a program may
	// key the work of a message by its ID. A copy for a named subscription
	// gets a new ID, as the first declaration of one gives.
	keepID := `s.sub = '' AND NOT EXISTS (SELECT 1 FROM ` + q.table + ` WHERE id = o.id)`
	return migrateSQL{
		pick: pick,
		// Copies them into the table of the queue, at ?5, one for each of
		// its subscriptions (subsSQL), as Publish does:
		//
		//   - waiting (0), or held by a Pop whose hold ended (1): waiting
		//     from when they came due. In the default subscription their
		//     takes count, and the error is the one of the attempt before: of
		//     a Retry, or ?6 for a hold that ended. A named subscription gets
		//     them as published, as the first declaration of one hands over
		//     those of the default subscription: so they are the same,
		//     whether the subscriptions were declared before the move or
		//     after.
		//   - confirmed (2): kept for the key until v0.2 would have let it
		//     go, 7 days from the Ack. None once that passed.
		//   - dead (3): dead at ?5, with their takes and their error, and
		//     for a Consume with Dead from then on.
		//
		// A message with a key the queue has, as one that a process of this
		// version published meanwhile, is not copied, unless it is dead: the
		// queue lets in one message with a key, and that one is handled. A
		// dead one was not, and is kept to be seen, or requeued.
		//
		// The copies with IDs they keep are written first: SQLite gives a
		// new ID past the largest the table has, so it is none of those.
		move: `INSERT INTO ` + q.table + ` (id, queue, sub, state, run_at, attempt, body, dedup_key, error, published_at, dead_at)
			SELECT CASE WHEN ` + keepID + ` THEN o.id END, o.queue, s.sub,
				CASE o.state WHEN 2 THEN 2 WHEN 3 THEN 3 ELSE 0 END,
				CASE o.state WHEN 3 THEN ?5 ELSE o.run_at END,
				CASE WHEN o.state = 3 THEN o.attempt WHEN o.state = 2 OR s.sub <> '' THEN 0 ELSE o.attempt END,
				o.body, o.dedup_key,
				CASE WHEN o.state = 3 THEN o.error WHEN o.state = 2 OR s.sub <> '' THEN NULL WHEN o.state = 1 THEN ?6 ELSE o.error END,
				o.created_at,
				CASE o.state WHEN 3 THEN ?5 END
			FROM ` + o + ` AS o, (` + q.subsSQL() + `) AS s
			WHERE o.id IN (` + pick + `)
				AND (o.state <> 2 OR o.run_at > ?5)
				AND (o.state = 3 OR o.dedup_key IS NULL OR NOT EXISTS (SELECT 1 FROM ` + q.table + `
					WHERE queue = ?1 AND dedup_key = o.dedup_key AND NOT (state = 2 AND run_at <= ?5)))
			ORDER BY NOT (` + keepID + `), o.run_at, o.id, s.sub`,
		// Of the messages with IDs in the JSON array ?2, deletes those with
		// no key, and those whose key v0.2 kept no more by ?3.
		drop: `DELETE FROM ` + o + ` WHERE id IN (` + ids + `) AND (dedup_key IS NULL OR state = 2 AND run_at <= ?3)`,
		// Makes the others marks: copied, or not as the queue has their key,
		// they hold it in the table of v0.2.
		mark: `UPDATE ` + o + ` SET state = 2, run_at = ` + strconv.FormatInt(markAt, 10) + `, body = x'', token = 0, error = NULL, ended_at = ?3
			WHERE id IN (` + ids + `) AND dedup_key IS NOT NULL`,
		// The marks of keys the queue holds no more, after ID ?2, the first
		// ?3 by ID, read in the index of v0.2 on (queue, state, run_at).
		marks: `SELECT id FROM ` + o + ` AS o WHERE queue = ?1 AND ` + mark + ` AND id > ?2 AND NOT ` + held + `
			ORDER BY id LIMIT ?3`,
		// Deletes those with IDs in the JSON array ?2 whose key the queue
		// still holds no more.
		unmark: `DELETE FROM ` + o + ` AS o WHERE id IN (` + ids + `) AND ` + mark + ` AND NOT ` + held,
	}
}

// migrate moves the messages of the queue from the table of v0.2, if the
// database has it and the queue is on the default table: those that wait,
// those whose hold ended, those confirmed and kept for their key, and those
// dead. A message that a process of v0.2 holds stays until it is confirmed
// or its hold ends, so that its Ack finds it: a later run moves what is
// left then. New and each round of cleanup run it, so what processes of
// v0.2 push meanwhile moves too.
//
// The messages move a batch at a time, each batch copied and deleted in
// one transaction: so each moves once, also when processes of this version
// move them at once, and other writes go on in between. A message with a
// key leaves a mark in its place, which keeps v0.2 from publishing the key
// while the queue has it, and the marks of keys the queue let go are
// deleted. The table of v0.2 is left in place, with its schema: a process
// of v0.2 that runs still writes to it.
func (q *Queue) migrate(ctx context.Context) error {
	if !q.fromV02 {
		// The messages of the default table of v0.2 go to the default table
		// only: a queue of the same name on another table is another queue.
		return nil
	}
	rctx, cancel := context.WithTimeout(ctx, q.wait)
	var old bool
	err := q.db.QueryRowContext(rctx, isOldSQL, oldTable).Scan(&old)
	cancel()
	if err != nil || !old {
		return err
	}
	// A batch copies a message for each subscription: so that it writes
	// about a batch of rows, it moves fewer messages when there are more.
	subs, err := q.subscriptions(ctx)
	if err != nil {
		return err
	}
	n := max(1, q.lim.batch/max(1, len(subs)))
	s := q.migrateSQL()
	for _, state := range []int{0, 1, 2, 3} {
		for {
			moved, err := q.moveBatch(ctx, s, state, n)
			if err != nil {
				return err
			}
			if moved < n {
				break
			}
		}
	}
	if err := q.unmark(ctx, s); err != nil {
		return fmt.Errorf("queue: deleting the marks of %s: %w", oldTable, err)
	}
	return nil
}

// moveBatch moves up to n messages of the queue in state state of v0.2,
// in one transaction, and says how many it took from the table of v0.2.
func (q *Queue) moveBatch(ctx context.Context, s migrateSQL, state, n int) (int, error) {
	wctx, cancel := context.WithTimeout(ctx, q.wait)
	defer cancel()
	tx, err := q.db.BeginTx(wctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// One time for the statements, so that they pick the same messages. It
	// is read before they run, so a hold it sees as ended has ended.
	now := time.Now().UnixMilli()
	var due int64
	switch state {
	case 1:
		due = now // a hold that ended
	case 2:
		due = markAt - 1 // not the marks
	default:
		due = never
	}
	// The copy is the first statement, a write: SQLite waits for the write
	// lock then, as long as the busy timeout lets it, also in a transaction
	// that BEGIN DEFERRED began. A read first would see the database as it
	// was before the write lock, and a write after another process wrote
	// would fail at once.
	if _, err := tx.ExecContext(wctx, s.move, q.name, state, due, n, now, leaseEnded, queuehook.Wake{}); err != nil {
		return 0, fmt.Errorf("queue: moving the messages of %s: %w", oldTable, err)
	}
	// The messages the copy read: the same, as the transaction has the write
	// lock now and changed nothing in the table of v0.2.
	picked, err := values[int64](wctx, tx, s.pick, q.name, state, due, n)
	if err != nil {
		return 0, fmt.Errorf("queue: moving the messages of %s: %w", oldTable, err)
	}
	list, err := json.Marshal(picked)
	if err != nil {
		return 0, err
	}
	for _, query := range []string{s.drop, s.mark} {
		if _, err := tx.ExecContext(wctx, query, q.name, string(list), now); err != nil {
			return 0, fmt.Errorf("queue: moving the messages of %s: %w", oldTable, err)
		}
	}
	if err := tx.Commit(); err != nil {
		if errors.Is(err, sql.ErrTxDone) && wctx.Err() != nil {
			// database/sql rolled the transaction back as wctx ended, and
			// says only that it is done.
			return 0, fmt.Errorf("%w: %w", wctx.Err(), err)
		}
		return 0, err
	}
	return len(picked), nil
}

// unmark deletes the marks of the queue whose keys the queue holds no more,
// in one pass over them by ID. It reads up to a batch of them at a time
// without the write lock, and deletes those whose keys the queue still
// holds no more with a write of its own: the write lock is held for the
// batch only, not while the marks whose keys the queue holds are read.
func (q *Queue) unmark(ctx context.Context, s migrateSQL) error {
	var after int64
	for {
		rctx, cancel := context.WithTimeout(ctx, q.wait)
		found, err := values[int64](rctx, q.db, s.marks, q.name, after, q.lim.batch)
		cancel()
		if err != nil || len(found) == 0 {
			return err
		}
		list, err := json.Marshal(found)
		if err != nil {
			return err
		}
		wctx, cancel := context.WithTimeout(ctx, q.wait)
		_, err = q.exec(wctx, s.unmark, q.name, string(list))
		cancel()
		if err != nil || len(found) < q.lim.batch {
			return err
		}
		after = found[len(found)-1]
	}
}
