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

	"github.com/liustack/sqlite/internal/queuewatch"
)

func init() {
	queuewatch.Option = func(w queuewatch.Config) any {
		return Option(func(c *config) { c.watch = &w })
	}
}

// watchLimits makes lim those of a queue of package watcher, as w says.
// Its messages are changes of a table, which a program reads to keep
// something else in step: a change dropped is lost without a word. So a
// message that came due waits however long no Consume takes it, and a dead
// one is kept until it expires, however many there are.
func watchLimits(lim *limits, w *queuewatch.Config) {
	lim.stale = 0
	lim.maxDead = 0
	if w.DeadFor > 0 {
		lim.deadFor = w.DeadFor
	}
}

// expire drops the dead messages of sub that died by before, up to a
// batch with each statement. For a queue of package watcher, each runs in
// a transaction of its own with the count of watch.Expired.
func (q *Queue) expire(ctx context.Context, query, sub string, keep, before int64) error {
	if q.watch == nil || q.watch.Expired == nil {
		return q.batches(ctx, query, q.name, sub, keep, before, q.lim.batch)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := q.expireBatch(ctx, query, sub, keep, before)
		if err != nil {
			return err
		}
		if n < int64(q.lim.batch) {
			return nil
		}
	}
}

// expireBatch drops up to a batch of expired dead messages of sub and
// counts them, in one transaction, and says how many.
func (q *Queue) expireBatch(ctx context.Context, query, sub string, keep, before int64) (int64, error) {
	wctx, cancel := context.WithTimeout(ctx, q.wait)
	defer cancel()
	tx, err := q.db.BeginTx(wctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	n, err := changed(tx.ExecContext(wctx, query, q.name, sub, keep, before, q.lim.batch))
	if err != nil || n == 0 {
		return 0, err
	}
	if err := q.watch.Expired(wctx, tx, n); err != nil {
		return 0, fmt.Errorf("queue: counting %d dead messages that expired: %w", n, err)
	}
	if err := tx.Commit(); err != nil {
		if errors.Is(err, sql.ErrTxDone) && wctx.Err() != nil {
			return 0, fmt.Errorf("%w: %w", wctx.Err(), err)
		}
		return 0, err
	}
	return n, nil
}
