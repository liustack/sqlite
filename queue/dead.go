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

type deadConfig struct {
	after int64
}

// DeadOption is an option of Dead: After.
type DeadOption interface{ deadOption(*deadConfig) }

type afterOption int64

func (o afterOption) deadOption(c *deadConfig) { c.after = int64(o) }

// After has Dead list the dead messages after the one with ID id: the next
// page.
func After(id int64) DeadOption { return afterOption(id) }

// deadSQL is the statements on dead messages. Those on IDs take them in
// ?2, a JSON array, and change only the dead deliveries of queue ?1 in
// subscription ?3, while the queue has it as it was made at ?4 (NULL for
// the default subscription, which it has while it has no named one): one
// removed, or the default one of a queue that got a named one as they run,
// they leave as they are.
type deadSQL struct {
	list, requeue, remove string
}

func (q *Queue) deadSQL() deadSQL {
	d := q.deliveries
	// By ID: the + keeps SQLite from reading the dead deliveries of the
	// queue by an index that starts with the queue.
	dead := ` WHERE msg IN (SELECT value FROM json_each(?2)) AND +queue = ?1 AND sub = ?3 AND dead_at IS NOT NULL
		AND (SELECT declared_at FROM ` + q.subs + ` WHERE queue = ?1 AND sub = ?3) IS ?4
		AND (?3 <> '' OR NOT EXISTS (SELECT 1 FROM ` + q.subs + ` WHERE queue = ?1))`
	return deadSQL{
		// Up to ?4 dead messages of subscription ?2 after ID ?3.
		list: `SELECT d.msg, m.body, d.attempt, coalesce(d.error, ''), m.published_at, d.dead_at
			FROM ` + d + ` AS d JOIN ` + q.table + ` AS m ON m.id = d.msg
			WHERE d.queue = ?1 AND d.sub = ?2 AND d.dead_at IS NOT NULL AND d.msg > ?3 ORDER BY d.msg LIMIT ?4`,
		// Due at ?5, as if just published. Not one that a handler of dead
		// messages holds (state 4 until run_at): two handlers would run it
		// at once. One whose hold ended, as when the process of its handler
		// died, is held no more.
		requeue: `UPDATE ` + d + ` SET state = 0, run_at = ?5, attempt = 0, dead_attempt = 0, dead_at = NULL, token = 0, error = NULL` + dead +
			` AND (state = 3 OR state = 4 AND run_at <= ` + nowMS + `)`,
		// The triggers delete the message once no subscription has it to
		// handle, and keep its key.
		remove: `DELETE FROM ` + d + dead,
	}
}

// Dead is Subscription.Dead on the default subscription of the queue, that
// of a queue with no named subscription: it fails once the queue has one.
func (q *Queue) Dead(ctx context.Context, n int, opts ...DeadOption) ([]Message, error) {
	return q.def.Dead(ctx, n, opts...)
}

// Requeue is Subscription.Requeue on the default subscription of the
// queue, that of a queue with no named subscription: it fails once the
// queue has one, and changes nothing.
func (q *Queue) Requeue(ctx context.Context, ids []int64) (int, error) {
	return q.def.Requeue(ctx, ids)
}

// Delete is Subscription.Delete on the default subscription of the queue,
// that of a queue with no named subscription: it fails once the queue has
// one, and changes nothing.
func (q *Queue) Delete(ctx context.Context, ids []int64) (int, error) {
	return q.def.Delete(ctx, ids)
}

// Dead lists up to n dead messages of the subscription, by ID. With After
// it lists those after a message, to go through them a page at a time. A
// message has the same ID in every subscription: Requeue and Delete of the
// same subscription act on what Dead listed.
//
// A dead message stays until it is requeued or deleted, or for 30 days
// from when it died. A subscription keeps at most 10,000: past that, the
// oldest are deleted.
func (s *Subscription) Dead(ctx context.Context, n int, opts ...DeadOption) ([]Message, error) {
	var c deadConfig
	for _, o := range opts {
		o.deadOption(&c)
	}
	if n < 1 {
		return nil, fmt.Errorf("queue: Dead(%d): want 1 or more", n)
	}
	if err := s.usable(ctx); err != nil {
		return nil, err
	}
	q := s.q
	rows, err := q.db.QueryContext(ctx, q.deadSQL().list, q.name, s.name, c.after, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		m := Message{Queue: s.q.name, Sub: s.name}
		var published, died int64
		if err := rows.Scan(&m.ID, &m.Body, &m.Attempt, &m.Error, &published, &died); err != nil {
			return nil, err
		}
		m.PublishedAt, m.DeadAt = time.UnixMilli(published), time.UnixMilli(died)
		out = append(out, m)
	}
	return out, rows.Err()
}

// Requeue gives dead messages of the subscription back to it, to be taken
// now as if just published: their attempts count from 0 again, and the
// error that Dead lists is gone. A message has one ID in every
// subscription, and Requeue touches it only in this one. An ID that is not
// a dead message of the subscription is left out, and so is a dead message
// that a ConsumeDead holds for its handler, until the hold ends. It says
// how many it gave back, also when it fails: it works on up to 1,000 IDs at
// a time.
func (s *Subscription) Requeue(ctx context.Context, ids []int64) (int, error) {
	if err := s.usable(ctx); err != nil {
		return 0, err
	}
	q, st := s.q, s.q.deadSQL()
	return q.byIDs(ctx, "Requeue", ids, func(ctx context.Context, list string) (int64, error) {
		return changed(q.exec(ctx, st.requeue, q.name, list, s.name, s.at(), time.Now().UnixMilli(), queuehook.Wake{}))
	})
}

// Delete deletes dead messages of the subscription. A message has one ID in
// every subscription, and Delete touches it only in this one. A message
// with a key keeps it for 24 hours more, as a message handled does (Dedup).
// An ID that is not a dead message of the subscription is left out. It says
// how many it deleted, also when it fails: it works on up to 1,000 IDs at a
// time.
//
// Delete also deletes a dead message that a ConsumeDead holds for its
// handler: the context of that handler is cancelled at the next renewal of
// the hold, and what it returns finds no message, and is not written.
// Requeue leaves such a message out until the hold ends.
func (s *Subscription) Delete(ctx context.Context, ids []int64) (int, error) {
	if err := s.usable(ctx); err != nil {
		return 0, err
	}
	q, st := s.q, s.q.deadSQL()
	return q.byIDs(ctx, "Delete", ids, func(ctx context.Context, list string) (int64, error) {
		return changed(q.exec(ctx, st.remove, q.name, list, s.name, s.at()))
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
