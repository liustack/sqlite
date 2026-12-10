// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package watcher

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/liustack/sqlite/internal/queuewatch"
	"github.com/liustack/sqlite/queue"
)

// stopBatch is how many changes each statement of Stop deletes, so that the
// writes of others go on in between.
const stopBatch = 1000

// Stop stops watching the table for good: it drops its triggers in one
// transaction, so that a write that commits after it has no change. It
// keeps the record, which says the table is stopping and the ID
// of the last change written before, and then deletes the changes not
// handled yet, the dead ones too, a batch at a time, and the record last.
// A Run of the table returns ErrStopped at its next check, within a minute,
// and the contexts of its handlers end as their changes are deleted. A
// table that is not watched is left as it is, and Stop returns nil.
//
// If Stop stops before it deleted them all, as when ctx ends or the process
// dies, the table stays stopping: List shows it, Run returns ErrStopped,
// and Stop again, or New of the table, deletes the rest. No handler gets
// those changes. A New of the table while Stop deletes starts afresh, as
// it deletes them first: Stop deletes only the changes written before it
// dropped the triggers. Stop works on a table that is gone, or was renamed:
// it finds the triggers by their names.
func Stop(ctx context.Context, db *sql.DB, table string) error {
	if table == "" {
		return errors.New("watcher: Stop with no table")
	}
	low := lower(table)
	// Nothing of the package was ever in the database: nothing to write.
	if ok, err := hasTable(ctx, db, recordTable); err != nil || !ok {
		return err
	}
	var last sql.NullInt64
	err := func() error {
		tx, err := begin(ctx, db)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for _, name := range triggerNames(low) {
			if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS main.`+ident(name)); err != nil {
				return err
			}
		}
		rec, err := readRecord(ctx, tx, low)
		if err != nil || rec == nil {
			return err
		}
		if !rec.stopping.Valid {
			// Of the whole table: the last row, found at once, where
			// max(id) of the queue reads each row of it in an index while
			// it holds the write lock. The IDs are AUTOINCREMENT, and no
			// change of the table comes after the triggers are dropped:
			// those after it are of a New after this Stop.
			if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(id), 0) FROM main.`+queuewatch.Table).Scan(&rec.stopping); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE main.`+recordTable+` SET stopping = ?2 WHERE name = ?1`, low, rec.stopping); err != nil {
				return err
			}
		}
		last = rec.stopping
		return tx.Commit()
	}()
	if err == nil && last.Valid {
		err = finishStop(ctx, db, low, last.Int64)
	}
	if err != nil {
		return fmt.Errorf("watcher: Stop(%q): %w", table, err)
	}
	return nil
}

// stopSQL deletes up to ?3 deliveries of the changes of queue ?1 with an ID
// up to ?2. A change not handled has a delivery: the queue keeps no message
// after it is handled and has a subscription. Once its last delivery is
// deleted, the triggers of the queue delete the change. The deliveries are
// found by the index of their queue: a change of a watcher queue is not in
// the index of the messages by queue and ID, which has those of queues read
// by position only, and a read of the changes by ID alone would walk those
// of every queue of the table. +msg keeps SQLite from reading the
// deliveries by ID alone, of every queue.
var stopSQL = `DELETE FROM main.` + queuewatch.Table + `_deliveries WHERE (msg, sub) IN (
	SELECT msg, sub FROM main.` + queuewatch.Table + `_deliveries WHERE queue = ?1 AND +msg <= ?2 LIMIT ?3)`

// finishStop deletes the changes of a table stopping, whose name in lower
// case is low, up to the ID last, a batch at a time, and then its record,
// unless a New watches the table again by then.
func finishStop(ctx context.Context, db *sql.DB, low string, last int64) error {
	for {
		if stopHook != nil {
			stopHook()
		}
		res, err := db.ExecContext(ctx, stopSQL, queueName(low), last, stopBatch)
		if err != nil {
			return fmt.Errorf("deleting the changes: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n < stopBatch {
			break
		}
	}
	_, err := db.ExecContext(ctx, `DELETE FROM main.`+recordTable+` WHERE name = ?1 AND stopping = ?2`, low, last)
	return err
}

// stopHook, when set by a test, is called before each batch Stop deletes.
var stopHook func()

// TableStats is how the changes of a table watched stand.
type TableStats struct {
	// Table is the name of the table, as New was last given it.
	Table string
	// Since is when the table was first watched, since its last Stop.
	Since time.Time
	// Waiting is how many changes may be handed out now. Delayed is how
	// many come later: given back with RetryIn, or waiting after their
	// handler failed.
	Waiting, Delayed int
	// Held is how many are held for a handler that runs.
	Held int
	// Dead is how many are dead, which Dead lists.
	Dead int
	// Expired is how many dead changes were deleted 30 days after they
	// died, since the table was first watched.
	Expired int64
	// MissedAt is when the triggers of the table were found gone, as
	// after a migration, until a Run gave it to OnError: the zero time
	// when no such gap waits to be told.
	MissedAt time.Time
	// Stopping says Stop dropped the triggers of the table and did not
	// delete all its changes yet, as when it stopped part way. Stop again,
	// or New, ends it.
	Stopping bool
	// OldestWait is how long the change that came due first has waited to
	// be handed out, 0 when none waits. When it grows, no Run handles the
	// table, or not as fast as the changes come.
	OldestWait time.Duration
}

// Stats gives how the changes of a table watched stand. It reads an entry
// of an index for each change, so with a large backlog it takes longer.
func Stats(ctx context.Context, db *sql.DB, table string) (TableStats, error) {
	low := lower(table)
	rec, err := readRecord(ctx, db, low)
	if err != nil {
		return TableStats{}, err
	}
	if rec == nil {
		return TableStats{}, notWatched(table)
	}
	return stats(ctx, db, low, rec)
}

func notWatched(table string) error {
	return fmt.Errorf("watcher: table %q is not watched", table)
}

func stats(ctx context.Context, db *sql.DB, low string, rec *record) (TableStats, error) {
	q, err := openQueue(ctx, db, low)
	if err != nil {
		return TableStats{}, err
	}
	subs, err := q.Stats(ctx)
	if err != nil {
		return TableStats{}, err
	}
	out := TableStats{Table: rec.table, Since: rec.since, Expired: rec.expired, MissedAt: rec.missedAt, Stopping: rec.stopping.Valid}
	for _, s := range subs {
		out.Waiting += s.Waiting
		out.Delayed += s.Delayed
		out.Held += s.Held
		out.Dead += s.Dead
		out.OldestWait = max(out.OldestWait, s.OldestWait)
	}
	return out, nil
}

// List gives how the changes of each table watched stand, by name: to find
// a table that a program no longer handles, and that keeps its changes until
// Stop.
func List(ctx context.Context, db *sql.DB) ([]TableStats, error) {
	ok, err := hasTable(ctx, db, recordTable)
	if err != nil || !ok {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT name FROM main.`+recordTable+` ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []TableStats
	for _, low := range names {
		rec, err := readRecord(ctx, db, low)
		if err != nil {
			return nil, err
		}
		if rec == nil {
			continue // stopped since
		}
		s, err := stats(ctx, db, low, rec)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// watched gives the queue of a table watched.
func watched(ctx context.Context, db *sql.DB, table string) (*queue.Queue, error) {
	low := lower(table)
	rec, err := readRecord(ctx, db, low)
	if err != nil {
		return nil, err
	}
	switch {
	case rec == nil:
		return nil, notWatched(table)
	case rec.stopping.Valid:
		return nil, fmt.Errorf("watcher: table %q is stopping: Stop deletes its changes", table)
	}
	return openQueue(ctx, db, low)
}

// DeadOption is an option of Dead.
type DeadOption func(*int64)

// After has Dead list the dead changes after the one with ID id: the next
// page.
func After(id int64) DeadOption { return func(after *int64) { *after = id } }

// Dead lists up to n dead changes of a table, by ID: its Attempt is how
// many times it was handed out, and its Error why it died. With After it
// lists those after a change, to go through them a page at a time. A dead
// change stays until Requeue or DeleteDead, or for 30 days from when it
// died.
func Dead(ctx context.Context, db *sql.DB, table string, n int, opts ...DeadOption) ([]*Change, error) {
	var after int64
	for _, o := range opts {
		o(&after)
	}
	q, err := watched(ctx, db, table)
	if err != nil {
		return nil, err
	}
	dead, err := q.Dead(ctx, n, queue.After(after))
	if err != nil {
		return nil, err
	}
	out := make([]*Change, len(dead))
	for i, m := range dead {
		if out[i], err = changeOf(m.ID, m.Body, m.PublishedAt, m.Attempt, m.Error); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Requeue hands dead changes out again, now, their attempts counted from 0.
// An ID that is not a dead change of the table is left out. It says how many
// it gave back, also when it fails.
func Requeue(ctx context.Context, db *sql.DB, table string, ids ...int64) (int, error) {
	q, err := watched(ctx, db, table)
	if err != nil {
		return 0, err
	}
	return q.Requeue(ctx, ids)
}

// DeleteDead deletes dead changes of a table: not the rows of the table. An
// ID that is not a dead change of the table is left out. It says how many it
// deleted, also when it fails.
func DeleteDead(ctx context.Context, db *sql.DB, table string, ids ...int64) (int, error) {
	q, err := watched(ctx, db, table)
	if err != nil {
		return 0, err
	}
	return q.Delete(ctx, ids)
}
