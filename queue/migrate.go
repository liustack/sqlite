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

// migrateSQL is the statements that move the messages of queue ?1 from the
// table of v0.2.
type migrateSQL struct {
	move, drop string
}

// isOldSQL says whether the table ?1 is a table of queue v0.2: it has the
// columns of v0.2 and not those of this version. It reads the schema only.
const isOldSQL = `SELECT ` + isOld

// isOld is isOldSQL as a value in a statement.
const isOld = `(SELECT coalesce(sum(name IN ('created_at', 'ended_at')), 0) = 2 AND coalesce(sum(name = 'sub'), 0) = 0
	FROM pragma_table_info(?1, 'main'))`

// A process of v0.2 and one of this version that run at once let in one
// message with a key in a queue, as each does alone: four triggers on the
// table of v0.2, which run inside the writes of v0.2, keep the keys of the
// two tables apart.
//
//   - skipTrigger skips a row that v0.2 pushes with a key the queue has in
//     the default table, as a row with it does in the table of v0.2: Push
//     of v0.2 then pushes nothing and returns nil.
//   - markTrigger marks the key of a row that v0.2 pushes in the default
//     table, so that Publish takes it as taken.
//   - stateTrigger follows a row whose state v0.2 changes. Confirmed, its
//     key is kept until v0.2 lets it go (run_at), and no longer: its mark
//     becomes a row kept for the key until then, which goes as such rows
//     do, or there is one unless the queue has the key. In any other
//     state, as taken by v0.2 or requeued, the row is marked, unless it
//     is: a row that was there before the triggers has no mark.
//   - unmarkTrigger deletes the mark once v0.2 deletes the row: once it
//     was confirmed and its key kept no more, or moved here.
//
// The transaction that puts the triggers on writes nothing else, however
// many rows the table of v0.2 has, but for deleting the marks that a table
// of v0.2 dropped before left (addTriggers). Before each move, New and
// each round mark the rows of the queue that v0.2 holds and that have no
// mark, a batch at a time (markHeld): rows that v0.2 took before the
// triggers were there, and never confirmed, stay held. The other rows of
// the queue need no mark: the move takes each one, with its key, before
// New returns, and one that v0.2 takes or requeues first gets its mark
// from stateTrigger, one it confirms has its key kept. The rows of another
// queue are marked and moved by the New of that queue, before it returns,
// so before it publishes. A process whose New returned before the triggers
// were there, as when the table of v0.2 is made after it, gets them, and
// the marks of its queue, in its next round.
//
// A mark is a row of the default table with the queue and the key, in the
// default subscription, in state 2 (kept for its key) until never. Publish
// takes a row kept for its key until later as one that has the key, so it
// does a mark. No other row is in state 2 until never: a row is kept for
// its key for keepKey, and one of v0.2 until 7 days after its Ack.
// So a mark is no message: Consume, live or dead, hands out rows in states
// 0, 1, 3 and 4. Cleanup makes dead those in states 0 and 1, drops those
// dead (dead_at set), and deletes those kept until a time that passed.
// Dead, Requeue and Delete find dead rows, and the first declaration of a
// subscription hands over, and Unsubscribe drops, those in states 0, 1, 3
// and 4. Stats counts a mark as nothing, as it does a row kept for its
// key.
//
// The names of the triggers start with the name of the default table, as
// those of its indexes do, so that they are not the program's.
const (
	skipTrigger   = defaultTable + "_v02_skip"
	markTrigger   = defaultTable + "_v02_mark"
	stateTrigger  = defaultTable + "_v02_state"
	unmarkTrigger = defaultTable + "_v02_unmark"
)

// markAt is the run_at of a mark.
var markAt = strconv.FormatInt(never, 10)

// markSQL is the statements on the marks.
type markSQL struct {
	// The statements of the triggers, on the row of v0.2 that a statement
	// of v0.2 writes, NEW or OLD:
	//
	//   - taken: whether the default table has the key of NEW in its queue,
	//     as Publish takes it, but for a mark, which holds the key of a row
	//     of v0.2: that row has it, and the table of v0.2 tells.
	//   - mark: marks the key of NEW, unless it is marked.
	//   - keep and remark, of stateTrigger: when NEW is confirmed (state 2),
	//     keep turns the mark of its key into a row kept for the key until
	//     NEW.run_at, and remark keeps the key until then when no row has
	//     it, unless that time passed. Else remark marks the key of NEW,
	//     unless it is marked.
	//   - unmark: deletes the mark of the key of OLD.
	//
	// They find the key in the index of keys. The + keeps SQLite from
	// reading the marks of the queue instead, by the index on queue, sub,
	// state and run_at.
	taken, mark, keep, remark, unmark string
	// triggers are the statements that make the triggers.
	triggers []string
	// state gives whether the database has a table of v0.2 (?1), how many
	// of the triggers it has, and whether queue ?2 has marks.
	state string
	// unmarkStale deletes up to ?1 marks (all with -1) of keys that no row
	// of the table of v0.2 has, of every queue, each queue found in the
	// index after the one before it.
	unmarkStale string
	// markHeld marks up to ?2 keys of the rows of queue ?1 that v0.2
	// holds, unless they are marked. It reads those rows only, by the index
	// of v0.2 on queue, state and run_at: the + keeps SQLite from reading
	// all the keys of the queue by the index of keys of v0.2 instead.
	markHeld string
	// sweep deletes up to ?2 marks of queue ?1.
	sweep string
}

func (q *Queue) markSQL() markSQL {
	// A trigger of the main database finds the tables its statements name
	// in the main database.
	t := defaultTable
	isMark := `+sub = '' AND +state = 2 AND +run_at = ` + markAt
	key := ` FROM ` + t + ` WHERE queue = NEW.queue AND dedup_key = NEW.dedup_key`
	insert := `INSERT INTO ` + t + ` (queue, sub, state, run_at, body, dedup_key, published_at)
			SELECT NEW.queue, '', 2, `
	m := markSQL{
		taken: `EXISTS (SELECT 1` + key + ` AND NOT (state = 2 AND (run_at <= ` + nowMS + ` OR run_at = ` + markAt + `)))`,
		mark:  insert + markAt + `, x'', NEW.dedup_key, NEW.created_at WHERE NOT EXISTS (SELECT 1` + key + ` AND ` + isMark + `)`,
		keep:  `UPDATE ` + t + ` SET run_at = NEW.run_at WHERE NEW.state = 2 AND queue = NEW.queue AND dedup_key = NEW.dedup_key AND ` + isMark,
		remark: insert + `CASE WHEN NEW.state = 2 THEN NEW.run_at ELSE ` + markAt + ` END, x'', NEW.dedup_key, NEW.created_at
			WHERE CASE WHEN NEW.state = 2
				THEN NEW.run_at > ` + nowMS + ` AND NOT EXISTS (SELECT 1` + key + ` AND NOT (state = 2 AND run_at <= ` + nowMS + `))
				ELSE NOT EXISTS (SELECT 1` + key + ` AND ` + isMark + `) END`,
		unmark: `DELETE FROM ` + t + ` WHERE queue = OLD.queue AND dedup_key = OLD.dedup_key AND ` + isMark,
	}
	o := "main." + oldTable
	m.triggers = []string{
		`CREATE TRIGGER IF NOT EXISTS main.` + skipTrigger + ` BEFORE INSERT ON ` + oldTable + `
			WHEN NEW.dedup_key IS NOT NULL AND ` + m.taken + `
			BEGIN SELECT RAISE(IGNORE); END`,
		`CREATE TRIGGER IF NOT EXISTS main.` + markTrigger + ` AFTER INSERT ON ` + oldTable + `
			WHEN NEW.dedup_key IS NOT NULL
			BEGIN ` + m.mark + `; END`,
		`CREATE TRIGGER IF NOT EXISTS main.` + stateTrigger + ` AFTER UPDATE OF state ON ` + oldTable + `
			WHEN NEW.dedup_key IS NOT NULL
			BEGIN ` + m.keep + `; ` + m.remark + `; END`,
		`CREATE TRIGGER IF NOT EXISTS main.` + unmarkTrigger + ` AFTER DELETE ON ` + oldTable + `
			WHEN OLD.dedup_key IS NOT NULL
			BEGIN ` + m.unmark + `; END`,
	}
	inQueue := `sub = '' AND state = 2 AND run_at = ` + markAt
	m.state = `SELECT ` + isOld + `,
		(SELECT count(*) FROM main.sqlite_schema WHERE type = 'trigger'
			AND name IN ('` + skipTrigger + `', '` + markTrigger + `', '` + stateTrigger + `', '` + unmarkTrigger + `')),
		EXISTS (SELECT 1 FROM ` + q.table + ` WHERE queue = ?2 AND ` + inQueue + `)`
	m.unmarkStale = `DELETE FROM ` + q.table + ` WHERE id IN (
		WITH RECURSIVE qs(queue) AS (
			SELECT (SELECT min(queue) FROM ` + q.table + `)
			UNION ALL
			SELECT (SELECT min(queue) FROM ` + q.table + ` WHERE queue > qs.queue) FROM qs WHERE qs.queue IS NOT NULL)
		SELECT m.id FROM qs, ` + q.table + ` AS m WHERE m.queue = qs.queue AND m.sub = '' AND m.state = 2 AND m.run_at = ` + markAt + `
			AND NOT EXISTS (SELECT 1 FROM ` + o + ` WHERE queue = m.queue AND dedup_key = m.dedup_key)
		LIMIT ?1)`
	m.markHeld = `INSERT INTO ` + q.table + ` (queue, sub, state, run_at, body, dedup_key, published_at)
		SELECT o.queue, '', 2, ` + markAt + `, x'', o.dedup_key, o.created_at FROM ` + o + ` AS o
		WHERE o.queue = ?1 AND o.state = 1 AND +o.dedup_key IS NOT NULL
			AND NOT EXISTS (SELECT 1 FROM ` + q.table + ` WHERE queue = o.queue AND dedup_key = o.dedup_key
				AND +sub = '' AND +state = 2 AND +run_at = ` + markAt + `)
		LIMIT ?2`
	m.sweep = `DELETE FROM ` + q.table + ` WHERE id IN (SELECT id FROM ` + q.table + ` WHERE queue = ?1 AND ` + inQueue + ` LIMIT ?2)`
	return m
}

func (q *Queue) migrateSQL() migrateSQL {
	o := "main." + oldTable
	// The messages of v0.2 in state ?2 due by ?3: the first ?4 by when they
	// came due, read in the index of v0.2 on (queue, state, run_at).
	pick := `SELECT id FROM ` + o + ` WHERE queue = ?1 AND state = ?2 AND run_at <= ?3 ORDER BY run_at, id LIMIT ?4`
	// A message copied to the default subscription keeps its ID, unless the
	// table has it, as when the table of v0.2 was made again: a program may
	// key the work of a message by its ID. A copy for a named subscription
	// gets a new ID, as the first declaration of one gives.
	keepID := `s.sub = '' AND NOT EXISTS (SELECT 1 FROM ` + q.table + ` WHERE id = o.id)`
	return migrateSQL{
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
		// version published before the triggers were there, is not copied,
		// unless it is dead: the queue lets in one message with a key, and
		// that one is handled. A dead one was not, and is kept to be seen,
		// or requeued. The mark of a key is no message that has it: it is
		// the key of the message moved, and goes as its row of v0.2 does.
		// A message confirmed once the triggers were there has its key kept
		// already (stateTrigger), so it is not copied, and the row that
		// keeps the key stays.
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
					WHERE queue = ?1 AND dedup_key = o.dedup_key AND NOT (state = 2 AND (run_at <= ?5 OR run_at = ` + markAt + `))))
			ORDER BY NOT (` + keepID + `), o.run_at, o.id, s.sub`,
		// Deletes them from the table of v0.2.
		drop: `DELETE FROM ` + o + ` WHERE id IN (` + pick + `)`,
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
// move them at once, and other writes go on in between. The table of v0.2
// is left in place, with its schema: a process of v0.2 that runs still
// writes to it. Before the first move, migrate puts the triggers on it
// (markSQL), unless it has them. Once it is dropped, which runs no
// trigger, migrate deletes the marks of the queue.
func (q *Queue) migrate(ctx context.Context) error {
	if !q.fromV02 {
		// The messages of the default table of v0.2 go to the default table
		// only: a queue of the same name on another table is another queue.
		return nil
	}
	m := q.markSQL()
	rctx, cancel := context.WithTimeout(ctx, q.wait)
	var old, marked bool
	var triggers int
	err := q.db.QueryRowContext(rctx, m.state, oldTable, q.name).Scan(&old, &triggers, &marked)
	cancel()
	switch {
	case err != nil:
		return err
	case !old && marked:
		// The table of v0.2 was dropped, which ran no trigger: the marks of
		// the queue are of keys no row has.
		return q.batches(ctx, m.sweep, q.name, q.lim.batch)
	case !old:
		return nil
	case triggers < len(m.triggers):
		if err := q.addTriggers(ctx, m); err != nil {
			return err
		}
	}
	// The keys of the queue that v0.2 holds are marked before any of its
	// messages move, a batch at a time, each batch a write of its own. No
	// key is published in between: a process of this version publishes to
	// the queue only once its New returns, and New returns only after this
	// and the move. A process whose New returned before did both then, with
	// the triggers on, and they marked each key that v0.2 took since.
	if err := q.batches(ctx, m.markHeld, q.name, q.lim.batch); err != nil {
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
			if moved < int64(n) {
				break
			}
		}
	}
	return nil
}

// addTriggers puts the triggers on the table of v0.2 in one transaction:
// from then on each key that v0.2 pushes or takes is marked as it does, and
// each mark goes with its row. The keys v0.2 held before are marked by
// migrate next. A table of v0.2 that was dropped ran no trigger, and left
// the marks of its keys. Once the triggers are on, a mark of a key that no
// row of v0.2 has is one of those, and the same transaction deletes them
// all. Deleted before the triggers are on, the mark of a row that v0.2
// deletes in between would stay for good. Deleted after, in writes of
// their own, those left when the writes stop would stay for good too: the
// next round finds the triggers on and does not look. The transaction
// writes nothing else, so that it is short however large the table of v0.2
// is. When that table was dropped since migrate looked, it fails, as the
// move would, and the next round deletes the marks of the queue.
func (q *Queue) addTriggers(ctx context.Context, m markSQL) error {
	wctx, cancel := context.WithTimeout(ctx, q.wait)
	defer cancel()
	tx, err := q.db.BeginTx(wctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, s := range m.triggers {
		if _, err := tx.ExecContext(wctx, s); err != nil {
			return fmt.Errorf("queue: the triggers on %s: %w", oldTable, err)
		}
	}
	if _, err := tx.ExecContext(wctx, m.unmarkStale, -1); err != nil {
		return fmt.Errorf("queue: the triggers on %s: %w", oldTable, err)
	}
	if err := tx.Commit(); err != nil {
		if errors.Is(err, sql.ErrTxDone) && wctx.Err() != nil {
			// database/sql rolled the transaction back as wctx ended, and
			// says only that it is done.
			return fmt.Errorf("%w: %w", wctx.Err(), err)
		}
		return err
	}
	return nil
}

// moveBatch moves up to n messages of the queue in state state of v0.2,
// in one transaction, and says how many it took from the table of v0.2.
func (q *Queue) moveBatch(ctx context.Context, s migrateSQL, state, n int) (int64, error) {
	wctx, cancel := context.WithTimeout(ctx, q.wait)
	defer cancel()
	tx, err := q.db.BeginTx(wctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// One time for both statements, so that they pick the same messages.
	// It is read before they run, so a hold it sees as ended has ended.
	now := time.Now().UnixMilli()
	due := int64(never)
	if state == 1 {
		due = now // a hold that ended
	}
	if _, err := tx.ExecContext(wctx, s.move, q.name, state, due, n, now, leaseEnded, queuehook.Wake{}); err != nil {
		return 0, fmt.Errorf("queue: moving the messages of %s: %w", oldTable, err)
	}
	moved, err := changed(tx.ExecContext(wctx, s.drop, q.name, state, due, n))
	if err != nil {
		return 0, fmt.Errorf("queue: moving the messages of %s: %w", oldTable, err)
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
