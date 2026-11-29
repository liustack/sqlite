// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"time"

	"github.com/liustack/sqlite/internal/queuehook"
)

// MaxBatch is the most messages one PopN takes: a statement that changes
// more rows holds the write lock of the file for longer.
const MaxBatch = 1000

// batchSQL sets the statements of PopN and of AckAll, ReleaseAll and
// ExtendAll, for the table t.
//
// The four that change messages already held take them as ?1, a JSON array
// of [id, token], and their count as ?2. Each comes twice. The first changes
// the messages only when all of them are still held, and returns no rows:
// group commit can merge it with the writes of other callers, and it changed
// either all or none. When it changed none, the second changes those still
// held and returns them, which tells the caller the others. Rows keep it out
// of a merged commit, which is why it does not run first.
func (q *Queue) batchSQL(t string) {
	q.claimN = `UPDATE ` + t + ` SET state = 1, attempt = 1, token = ?1, run_at = ?2 WHERE id IN (
		SELECT m.id FROM ` + t + ` AS m WHERE m.queue = ?3 AND m.state = 0 AND m.attempt = 0 AND m.run_at <= ?4 ORDER BY m.run_at, m.id LIMIT ?5)`
	q.fetchN = `SELECT id, body, dedup_key IS NOT NULL FROM ` + t + ` WHERE queue = ?1 AND state = 1 AND run_at = ?2 AND token = ?3 ORDER BY id`
	q.releaseN = `UPDATE ` + t + ` SET state = 0, attempt = attempt - 1, run_at = ?1 WHERE id IN (
		SELECT m.id FROM ` + t + ` AS m WHERE m.queue = ?2 AND m.state = 1 AND m.run_at = ?3 AND m.token = ?4)`

	held := `WITH held(id, token) AS MATERIALIZED (SELECT value ->> 0, value ->> 1 FROM json_each(?1)) `
	all := ` WHERE id IN (SELECT id FROM held) AND
		(SELECT count(*) FROM held JOIN ` + t + ` AS m ON m.id = held.id WHERE m.token = held.token AND m.state = 1) = ?2`
	some := ` WHERE id IN (SELECT id FROM held) AND state = 1 AND (id, token) IN (SELECT id, token FROM held) RETURNING id, token`
	both := func(stmt string) (string, string) { return held + stmt + all, held + stmt + some }
	q.ackDeleteAll, q.ackDeleteSome = both(`DELETE FROM ` + t)
	q.ackKeepAll, q.ackKeepSome = both(`UPDATE ` + t + ` SET state = 2, body = x'', run_at = ?3, ended_at = ?4`)
	q.releaseAll, q.releaseSome = both(`UPDATE ` + t + ` SET state = 0, attempt = attempt - 1, run_at = ?3`)
	q.extendAll, q.extendSome = both(`UPDATE ` + t + ` SET run_at = ?3`)
}

// PopN takes up to n of the oldest messages that are ready, at most
// MaxBatch, with one write for all of them. It waits like Pop when none is
// ready, and returns as soon as one is: it does not wait for n. The
// messages come in the order of their IDs, which is the order they were
// pushed in, and each is a Message as Pop gives it, with the same Deadline:
// the time limit of all of them counts from the PopN.
//
// The messages wait in the memory of the caller, where no other Pop sees
// them. If the process dies, each waits for the time limit and has spent an
// attempt, so take no more than the handlers start on at once.
//
// A batch holds only messages that never spent an attempt. One that did,
// since its time limit passed or since a Retry, is handed out alone from
// then on: the message a process dies of, or a batch fails of, comes back
// with the others of its batch once, and after that it spends its attempts
// by itself. So the messages of a batch that failed are taken one by one,
// as slowly as with Pop. With MaxAttempts(1) that one time is the only
// one: every message of the batch is dead.
func (q *Queue) PopN(ctx context.Context, n int) ([]*Message, error) {
	if n < 1 || n > MaxBatch {
		return nil, fmt.Errorf("queue: a batch of %d messages: want 1 to %d", n, MaxBatch)
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		gen, fired := q.sig.Wait()
		msgs, until, listen, err := q.takeN(ctx, gen, n)
		if err != nil || len(msgs) > 0 {
			return msgs, err
		}
		if !listen {
			fired = nil
		}
		t := time.NewTimer(time.Until(until))
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-fired:
			t.Stop()
		case <-t.C:
		}
	}
}

// takeN takes messages if any is ready: the first in line alone when it has
// spent an attempt, else a batch of up to n. With none, until and listen
// are as take gives them.
func (q *Queue) takeN(ctx context.Context, gen uint64, n int) (msgs []*Message, until time.Time, listen bool, err error) {
	for {
		c, until, listen, err := q.candidate(ctx, gen)
		if c == nil {
			return nil, until, listen, err
		}
		if n == 1 || c.state != stateReady || c.attempt != 0 {
			m, err := q.takeOne(ctx, c)
			if err != nil {
				return nil, time.Time{}, false, err
			}
			if m != nil {
				return []*Message{m}, time.Time{}, false, nil
			}
			continue
		}
		msgs, err := q.claimBatch(ctx, n)
		q.takenN(c.id, msgs)
		if err != nil || len(msgs) > 0 {
			return msgs, time.Time{}, false, err
		}
	}
}

// claimBatch takes up to n messages that never spent an attempt, oldest
// first. It gives none when another Queue or process took them first.
func (q *Queue) claimBatch(ctx context.Context, n int) ([]*Message, error) {
	now := time.Now()
	token := rand.Int64N(math.MaxInt64) + 1
	deadline := time.UnixMilli(due(now, q.timeout))
	res, err := q.exec(ctx, q.claimN, token, deadline.UnixMilli(), q.name, now.UnixMilli(), n)
	if err != nil {
		// With ctx done as the statement ran, it may be committed.
		q.giveBackN(deadline, token)
		return nil, err
	}
	if taken, err := res.RowsAffected(); err != nil || taken == 0 {
		return nil, err
	}
	// The batch is the messages with this time limit and token: no index
	// has the token, and the one on the time limit finds them.
	rows, err := q.db.QueryContext(ctx, q.fetchN, q.name, deadline.UnixMilli(), token)
	if err != nil {
		q.giveBackN(deadline, token)
		return nil, err
	}
	defer rows.Close()
	var msgs []*Message
	for rows.Next() {
		m := &Message{Attempt: 1, Deadline: deadline, q: q, token: token}
		if err := rows.Scan(&m.ID, &m.Body, &m.keyed); err != nil {
			q.giveBackN(deadline, token)
			return nil, err
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		q.giveBackN(deadline, token)
		return nil, err
	}
	return msgs, nil
}

// takenN ends the taking of a batch that began with the message id, the
// first in line, and got msgs.
func (q *Queue) takenN(id int64, msgs []*Message) {
	q.mu.Lock()
	delete(q.claiming, id)
	if len(msgs) == 0 {
		q.ready = nil // as in taken
	} else {
		got := make(map[int64]struct{}, len(msgs))
		for _, m := range msgs {
			got[m.ID] = struct{}{}
		}
		rest := q.ready[:0]
		for _, c := range q.ready {
			if _, ok := got[c.id]; !ok {
				rest = append(rest, c)
			}
		}
		q.ready = rest
	}
	tell := q.passed
	q.passed = false
	q.mu.Unlock()
	if tell {
		q.sig.Fire()
	}
}

// giveBackN is giveBack for the batch taken with deadline and token.
func (q *Queue) giveBackN(deadline time.Time, token int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	q.exec(ctx, q.releaseN, time.Now().UnixMilli(), q.name, deadline.UnixMilli(), token, queuehook.Wake{})
	q.mu.Lock()
	q.empty = false
	q.mu.Unlock()
	q.sig.Fire()
}

// AckAll confirms the messages, as Ack does each. While all are held that
// is one write, or two when some have a key and some have none. It returns
// those no longer held and has confirmed the others: another Pop has taken
// them or made them dead, or they were confirmed or given back before.
// Finding them is one more write for each of the two kinds. When it returns
// an error, some may be confirmed.
func (q *Queue) AckAll(ctx context.Context, msgs []*Message) (expired []*Message, err error) {
	msgs, err = q.own(msgs)
	if err != nil {
		return nil, err
	}
	var plain, keyed []*Message
	for _, m := range msgs {
		if m.keyed {
			keyed = append(keyed, m)
		} else {
			plain = append(plain, m)
		}
	}
	expired, err = q.changeAll(ctx, plain, q.ackDeleteAll, q.ackDeleteSome)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	more, err := q.changeAll(ctx, keyed, q.ackKeepAll, q.ackKeepSome, now.Add(q.keep).UnixMilli(), now.UnixMilli())
	if err != nil {
		return nil, err
	}
	return inOrder(msgs, expired, more), nil
}

// ReleaseAll gives the messages back, as Release does each, with one write:
// they can be taken again at once, and the attempt does not count. It is
// for a process that stops with messages it did not handle. It returns
// those no longer held.
func (q *Queue) ReleaseAll(ctx context.Context, msgs []*Message) (expired []*Message, err error) {
	msgs, err = q.own(msgs)
	if err != nil {
		return nil, err
	}
	return q.changeAll(ctx, msgs, q.releaseAll, q.releaseSome, time.Now().UnixMilli(), queuehook.Wake{})
}

// ExtendAll moves the time limit of the messages to d from now, as Extend
// does each, with one write. It returns those no longer held, whose
// Deadline it leaves as it was.
func (q *Queue) ExtendAll(ctx context.Context, msgs []*Message, d time.Duration) (expired []*Message, err error) {
	if d <= 0 {
		return nil, fmt.Errorf("queue: extend by %v: want more than 0", d)
	}
	msgs, err = q.own(msgs)
	if err != nil {
		return nil, err
	}
	deadline := time.UnixMilli(due(time.Now(), d))
	args := []any{deadline.UnixMilli()}
	for _, m := range msgs {
		if deadline.Before(m.Deadline) {
			// As in Extend.
			args = append(args, queuehook.Wake{})
			break
		}
	}
	expired, err = q.changeAll(ctx, msgs, q.extendAll, q.extendSome, args...)
	if err != nil {
		return nil, err
	}
	gone := make(map[*Message]struct{}, len(expired))
	for _, m := range expired {
		gone[m] = struct{}{}
	}
	for _, m := range msgs {
		if _, ok := gone[m]; !ok {
			m.Deadline = deadline
		}
	}
	return expired, nil
}

// own checks that the messages are of this queue, and takes out one that
// is there twice.
func (q *Queue) own(msgs []*Message) ([]*Message, error) {
	type hold struct{ id, token int64 }
	seen := make(map[hold]struct{}, len(msgs))
	out := make([]*Message, 0, len(msgs))
	for _, m := range msgs {
		if m == nil {
			return nil, errors.New("queue: a nil message")
		}
		// The signal is the file's: a queue of the same name in another
		// database is another queue.
		if m.q == nil || m.q.sig != q.sig || m.q.table != q.table || m.q.name != q.name {
			return nil, fmt.Errorf("queue: message %d is not of the queue %q", m.ID, q.name)
		}
		h := hold{m.ID, m.token}
		if _, twice := seen[h]; twice {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, m)
	}
	return out, nil
}

// changeAll runs all on msgs, which changes them when every one is still
// held, and else some, which changes those that are. It returns the others.
// args are the parameters of both from ?3 on.
func (q *Queue) changeAll(ctx context.Context, msgs []*Message, all, some string, args ...any) (expired []*Message, err error) {
	if len(msgs) == 0 {
		return nil, nil
	}
	type hold [2]int64
	holds := make([]hold, len(msgs))
	for i, m := range msgs {
		holds[i] = hold{m.ID, m.token}
	}
	held, err := json.Marshal(holds)
	if err != nil {
		return nil, err
	}
	args = append([]any{string(held), len(msgs)}, args...)
	res, err := q.exec(ctx, all, args...)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n == int64(len(msgs)) {
		return nil, err
	}
	if len(args) == 2 {
		args = args[:1] // some has no use for the count, and then no ?2
	}
	rows, err := q.db.QueryContext(ctx, some, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	changed := make(map[hold]struct{}, len(msgs))
	for rows.Next() {
		var h hold
		if err := rows.Scan(&h[0], &h[1]); err != nil {
			return nil, err
		}
		changed[h] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The write is committed as the rows end.
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, m := range msgs {
		if _, ok := changed[hold{m.ID, m.token}]; !ok {
			expired = append(expired, m)
		}
	}
	return expired, nil
}

// inOrder gives the messages of a and b in the order msgs has them.
func inOrder(msgs, a, b []*Message) []*Message {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	in := make(map[*Message]struct{}, len(a)+len(b))
	for _, m := range a {
		in[m] = struct{}{}
	}
	for _, m := range b {
		in[m] = struct{}{}
	}
	out := make([]*Message, 0, len(in))
	for _, m := range msgs {
		if _, ok := in[m]; ok {
			out = append(out, m)
		}
	}
	return out
}
