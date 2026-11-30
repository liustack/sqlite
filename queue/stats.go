// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"time"
)

// SubStats is how the messages of a subscription stand.
type SubStats struct {
	// Sub is the name of the subscription, "" for the default one.
	Sub string
	// Waiting is how many messages may be taken now. Delayed is how many
	// come due later: published with Delay or At, given back with RetryIn,
	// or waiting after their handler failed.
	Waiting, Delayed int
	// Held is how many are held for a handler that runs.
	Held int
	// Dead is how many are dead.
	Dead int
	// OldestWait is how long the message that came due first has waited
	// to be taken, 0 when none waits. When it grows, no Consume takes the
	// messages of the subscription, or not as fast as they come.
	OldestWait time.Duration
}

// statsSQL counts the messages of subscription ?2 of queue ?1 at ?3, and
// gives when the first waiting one, and the first held one, came due.
func (q *Queue) statsSQL() string {
	in := ` FROM ` + q.table + ` WHERE queue = ?1 AND sub = ?2`
	return `SELECT
		(SELECT count(*)` + in + ` AND state = 0 AND run_at <= ?3) + (SELECT count(*)` + in + ` AND state = 1 AND run_at <= ?3),
		(SELECT count(*)` + in + ` AND state = 0 AND run_at > ?3),
		(SELECT count(*)` + in + ` AND state = 1 AND run_at > ?3),
		(SELECT count(*)` + in + ` AND dead_at IS NOT NULL),
		(SELECT min(run_at)` + in + ` AND state = 0),
		(SELECT min(run_at)` + in + ` AND state = 1)`
}

// Stats gives how the messages of each subscription of the queue stand, by
// name: of the default subscription when the queue has no named one. A
// message held whose hold ended, as when its process died, is waiting.
//
// Stats reads an entry of an index for each message of the queue, so with
// a large backlog it takes longer.
func (q *Queue) Stats(ctx context.Context) ([]SubStats, error) {
	subs, err := q.subscriptions(ctx)
	if err != nil {
		return nil, err
	}
	if len(subs) == 0 {
		subs = []string{""}
	}
	query := q.statsSQL()
	out := make([]SubStats, 0, len(subs))
	for _, sub := range subs {
		now := time.Now()
		s := SubStats{Sub: sub}
		var waiting, held *int64
		if err := q.db.QueryRowContext(ctx, query, q.name, sub, now.UnixMilli()).Scan(
			&s.Waiting, &s.Delayed, &s.Held, &s.Dead, &waiting, &held); err != nil {
			return nil, err
		}
		for _, at := range []*int64{waiting, held} {
			if at == nil {
				continue
			}
			if w := now.Sub(time.UnixMilli(*at)); w > s.OldestWait {
				s.OldestWait = w
			}
		}
		out = append(out, s)
	}
	return out, nil
}
