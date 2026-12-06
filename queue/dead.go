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
	"time"

	"github.com/liustack/sqlite/internal/queuehook"
)

// DeadMessage is a dead message as Dead lists it.
type DeadMessage struct {
	ID   int64
	Body []byte
	// Attempt is how many times the message was taken before it died.
	Attempt int
	// Error is why the message died: the error of its last attempt, or
	// what the queue says, such as a hold that ended or a message due and
	// not taken. A Consume with Dead does not change it.
	Error       string
	PublishedAt time.Time
	DeadAt      time.Time
}

type deadConfig struct {
	sub   string
	named bool
	after int64
}

// DeadOption is an option of Dead: Sub and After.
type DeadOption interface{ deadOption(*deadConfig) }

func (o SubOption) deadOption(c *deadConfig) { c.sub, c.named = o.name, true }

type afterOption int64

func (o afterOption) deadOption(c *deadConfig) { c.after = int64(o) }

// After has Dead list the dead messages after the one with ID id: the next
// page.
func After(id int64) DeadOption { return afterOption(id) }

// keepRow, set by an UPDATE, makes a row what is left of a message no
// subscription has to handle any more: no body, kept for its key for ?3 ms
// from when the statement runs.
const keepRow = `state = 2, body = x'', error = NULL, dead_at = NULL, token = 0, run_at = ` + nowMS + ` + ?3`

// deadSQL is the statements on dead messages. Those on IDs take them in
// ?2, a JSON array, and change only the dead messages of queue ?1.
type deadSQL struct {
	list, requeue, remove, keep string
}

func (q *Queue) deadSQL() deadSQL {
	t := q.table
	// By ID: the + keeps SQLite from reading the dead messages of the
	// queue, or its keys, by an index that starts with the queue.
	dead := ` WHERE id IN (SELECT value FROM json_each(?2)) AND +queue = ?1 AND dead_at IS NOT NULL`
	return deadSQL{
		// Up to ?4 dead messages of subscription ?2 after ID ?3.
		list: `SELECT id, body, attempt, coalesce(error, ''), published_at, dead_at FROM ` + t + `
			WHERE queue = ?1 AND sub = ?2 AND dead_at IS NOT NULL AND id > ?3 ORDER BY id LIMIT ?4`,
		// Due at ?3, as if just published. Not one that a handler of dead
		// messages holds (state 4 until run_at): two handlers would run it
		// at once. One whose hold ended, as when the process of its handler
		// died, is held no more.
		requeue: `UPDATE ` + t + ` SET state = 0, run_at = ?3, attempt = 0, dead_attempt = 0, dead_at = NULL, token = 0, error = NULL` + dead +
			` AND (state = 3 OR state = 4 AND run_at <= ` + nowMS + `)`,
		remove: `DELETE FROM ` + t + dead + ` AND dedup_key IS NULL`,
		keep:   `UPDATE ` + t + ` SET ` + keepRow + dead + ` AND dedup_key IS NOT NULL`,
	}
}

// Dead lists up to n dead messages of a subscription, by ID: those of the
// default subscription, or with Sub those of a named one. With After it
// lists those after a message, to go through them a page at a time.
//
// A dead message stays until it is requeued or deleted, or for 30 days
// from when it died. A subscription keeps at most 10,000: past that, the
// oldest are deleted.
func (q *Queue) Dead(ctx context.Context, n int, opts ...DeadOption) ([]DeadMessage, error) {
	var c deadConfig
	for _, o := range opts {
		o.deadOption(&c)
	}
	if n < 1 {
		return nil, fmt.Errorf("queue: Dead(%d): want 1 or more", n)
	}
	subs, err := q.subscriptions(ctx)
	if err != nil {
		return nil, err
	}
	if err := q.checkSub(subs, c.named, c.sub); err != nil {
		return nil, err
	}
	rows, err := q.db.QueryContext(ctx, q.deadSQL().list, q.name, c.sub, c.after, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DeadMessage
	for rows.Next() {
		var m DeadMessage
		var published, died int64
		if err := rows.Scan(&m.ID, &m.Body, &m.Attempt, &m.Error, &published, &died); err != nil {
			return nil, err
		}
		m.PublishedAt, m.DeadAt = time.UnixMilli(published), time.UnixMilli(died)
		out = append(out, m)
	}
	return out, rows.Err()
}

// Requeue gives dead messages back to their subscriptions, to be taken now
// as if just published: their attempts count from 0 again, and the error
// that Dead lists is gone. An ID that is not a dead message of the queue
// is left out, and so is a dead message that a Consume with Dead holds for
// its handler, until the hold ends. It says how many messages it gave
// back, also when it fails: it works on up to 1,000 IDs at a time.
func (q *Queue) Requeue(ctx context.Context, ids ...int64) (int, error) {
	s := q.deadSQL()
	return q.byIDs(ctx, "Requeue", ids, func(ctx context.Context, list string) (int64, error) {
		return changed(q.exec(ctx, s.requeue, q.name, list, time.Now().UnixMilli(), queuehook.Wake{}))
	})
}

// Delete deletes dead messages. A message with a key keeps it for 24 hours
// more, as a message handled does (Dedup). An ID that is not a dead message
// of the queue is left out. It says how many messages it deleted, also when
// it fails: it works on up to 1,000 IDs at a time.
//
// Delete also deletes a dead message that a Consume with Dead holds for its
// handler: the context of that handler is cancelled at the next renewal of
// the hold, and what it returns finds no message, and is not written.
// Requeue leaves such a message out until the hold ends.
func (q *Queue) Delete(ctx context.Context, ids ...int64) (int, error) {
	s := q.deadSQL()
	return q.byIDs(ctx, "Delete", ids, func(ctx context.Context, list string) (int64, error) {
		kept, err := changed(q.exec(ctx, s.keep, q.name, list, q.lim.keepKey.Milliseconds()))
		if err != nil {
			return 0, err
		}
		removed, err := changed(q.exec(ctx, s.remove, q.name, list))
		return kept + removed, err
	})
}

// changed gives how many rows a statement changed.
func changed(res sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// byIDs runs f on ids, given as JSON arrays of up to batch IDs, each run
// waiting for a connection and the write lock as Publish does (op names the
// call in the error of a wait that runs out). It adds up
// the rows that f says each run changed.
func (q *Queue) byIDs(ctx context.Context, op string, ids []int64, f func(ctx context.Context, list string) (int64, error)) (int, error) {
	var n int64
	for len(ids) > 0 {
		chunk := ids[:min(len(ids), q.lim.batch)]
		ids = ids[len(chunk):]
		list, err := json.Marshal(chunk)
		if err != nil {
			return int(n), err
		}
		wctx, cancel := context.WithTimeout(ctx, q.wait)
		c, err := f(wctx, string(list))
		timedOut := ctx.Err() == nil && wctx.Err() != nil && errors.Is(err, wctx.Err())
		cancel()
		if timedOut {
			err = q.waitedError(op)
		}
		n += c
		if err != nil {
			return int(n), err
		}
	}
	return int(n), nil
}
