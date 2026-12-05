// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"time"

	"github.com/liustack/sqlite/internal/queuehook"
)

// SubStats is how the messages of a subscription stand.
type SubStats struct {
	// Sub is the name of the subscription, "" for the default one.
	Sub string
	// Waiting is how many messages may be taken now. Delayed is how many
	// come due later: published with Delay or At, given back with RetryIn,
	// or waiting after their handler failed.
	Waiting, Delayed int
	// Held is how many are held for a Consume: for a handler that runs and,
	// with Prefetch, taken ahead or with the result not yet written.
	Held int
	// Dead is how many are dead.
	Dead int
	// OldestWait is how long the message that came due first has waited
	// to be taken, 0 when none waits. When it grows, no Consume takes the
	// messages of the subscription, or not as fast as they come.
	OldestWait time.Duration
}

// statsSQL counts, for each subscription of queue ?1, its messages at the
// time it runs, and gives when the first waiting one, and the first held
// one, came due, and that time. It is one statement, so that it reads the
// table at one time, and reads the clock once, as it starts.
// Its common table expression is named with _liustack_, as in cleanSQL.
func (q *Queue) statsSQL() string {
	in := ` FROM ` + q.table + ` WHERE queue = ?1 AND sub = s.sub`
	return `WITH _liustack_now(now) AS MATERIALIZED (SELECT ` + nowMS + `)
		SELECT s.sub,
		(SELECT count(*)` + in + ` AND state = 0 AND run_at <= c.now) + (SELECT count(*)` + in + ` AND state = 1 AND run_at <= c.now),
		(SELECT count(*)` + in + ` AND state = 0 AND run_at > c.now),
		(SELECT count(*)` + in + ` AND state = 1 AND run_at > c.now),
		(SELECT count(*)` + in + ` AND dead_at IS NOT NULL),
		(SELECT min(run_at)` + in + ` AND state = 0),
		(SELECT min(run_at)` + in + ` AND state = 1),
		c.now
		FROM (` + q.subsSQL() + `) AS s, _liustack_now AS c ORDER BY s.sub`
}

// Stats gives how the messages of each subscription of the queue stand, by
// name: of the default subscription when the queue has no named one. A
// message held whose hold ended, as when its process died, is waiting. It
// reads all the subscriptions at one time.
//
// Stats reads an entry of an index for each message of the queue, so with
// a large backlog it takes longer.
func (q *Queue) Stats(ctx context.Context) ([]SubStats, error) {
	rows, err := q.db.QueryContext(ctx, q.statsSQL(), q.name, queuehook.Own{})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SubStats
	for rows.Next() {
		var s SubStats
		var waiting, held *int64
		var now int64
		if err := rows.Scan(&s.Sub, &s.Waiting, &s.Delayed, &s.Held, &s.Dead, &waiting, &held, &now); err != nil {
			return nil, err
		}
		for _, at := range []*int64{waiting, held} {
			if at == nil {
				continue
			}
			if w := time.Duration(now-*at) * time.Millisecond; w > s.OldestWait {
				s.OldestWait = w
			}
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
