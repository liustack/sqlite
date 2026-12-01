// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// v02 is the table of queue v0.2 when New was given no Table, and the
// statements of v0.2 on it, as main had them at v0.2.1.
const v02 = "main.liustack_queue"

var v02Schema = []string{
	`CREATE TABLE IF NOT EXISTS ` + v02 + ` (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		queue      TEXT    NOT NULL,
		body       BLOB    NOT NULL,
		state      INTEGER NOT NULL,
		run_at     INTEGER NOT NULL,
		attempt    INTEGER NOT NULL DEFAULT 0,
		token      INTEGER NOT NULL DEFAULT 0,
		dedup_key  TEXT,
		error      TEXT,
		created_at INTEGER NOT NULL,
		ended_at   INTEGER
	) STRICT`,
	`CREATE INDEX IF NOT EXISTS ` + v02 + `_due ON liustack_queue(queue, state, run_at)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS ` + v02 + `_key ON liustack_queue(queue, dedup_key) WHERE dedup_key IS NOT NULL`,
}

const (
	v02Push = `INSERT INTO ` + v02 + `(queue, body, state, run_at, dedup_key, created_at) VALUES (?1, ?2, 0, ?3, ?4, ?5)
		ON CONFLICT(queue, dedup_key) WHERE dedup_key IS NOT NULL DO NOTHING`
	v02Probe     = `SELECT id, state, attempt, token FROM ` + v02 + ` WHERE queue = ?1 AND state IN (0, 1) AND run_at <= ?2 ORDER BY run_at, id LIMIT ?3`
	v02Claim     = `UPDATE ` + v02 + ` SET state = 1, attempt = attempt + 1, token = ?2, run_at = ?1 WHERE id = ?3 AND token = ?4 AND state = ?5 AND run_at <= ?6`
	v02Body      = `SELECT body, dedup_key IS NOT NULL FROM ` + v02 + ` WHERE id = ?1 AND token = ?2 AND state = 1`
	v02AckDelete = `DELETE FROM ` + v02 + ` WHERE id = ?1 AND token = ?2 AND state = 1`
	v02AckKeep   = `UPDATE ` + v02 + ` SET state = 2, body = x'', run_at = ?1, ended_at = ?2 WHERE id = ?3 AND token = ?4 AND state = 1`
	v02Retry     = `UPDATE ` + v02 + ` SET state = CASE WHEN attempt >= ?1 THEN 3 ELSE 0 END, run_at = ?2, error = ?3,
		ended_at = CASE WHEN attempt >= ?1 THEN ?4 END WHERE id = ?5 AND token = ?6 AND state = 1`
	v02Fail    = `UPDATE ` + v02 + ` SET state = 3, error = ?1, ended_at = ?2 WHERE id = ?3 AND token = ?4 AND state = 1`
	v02Release = `UPDATE ` + v02 + ` SET state = 0, attempt = attempt - 1, run_at = ?1 WHERE id = ?2 AND token = ?3 AND state = 1`
	v02Purge   = `DELETE FROM ` + v02 + ` WHERE id IN (SELECT id FROM ` + v02 + ` WHERE queue = ?1 AND state = 2 AND run_at <= ?2 LIMIT 100)`
	// v02Requeue is how the docs of v0.2 requeue a dead message.
	v02Requeue = `UPDATE liustack_queue SET state = 0, attempt = 0, run_at = 0, error = NULL, ended_at = NULL WHERE id = ? AND state = 3`
)

// v02PushKey pushes a message with key as Push of v0.2 does, due now, and
// says whether it went in. Push of v0.2 returns the error of the statement
// only, so it returns nil when the message did not go in.
func v02PushKey(t *testing.T, db *sql.DB, queue, body, key string) bool {
	t.Helper()
	now := ms(time.Now())
	res, err := db.Exec(v02Push, queue, []byte(body), now, key, now)
	if err != nil {
		t.Fatalf("Push of v0.2 with key %s: %v", key, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		t.Fatal(err)
	}
	return n == 1
}

// marks gives the keys of the queue that the table of the queue holds for
// messages of v0.2: in state 2, kept until the largest time.
func marks(t *testing.T, db *sql.DB, queue string) []string {
	t.Helper()
	var out []string
	for _, r := range rowsOf(t, db, defaultTable, "queue = ? AND state = 2 AND run_at = 9223372036854775807", queue) {
		if r.sub != "" || len(r.body) != 0 || r.err.Valid {
			t.Fatalf("a mark that is more: %+v", r)
		}
		out = append(out, r.key.String)
	}
	slices.Sort(out)
	return out
}

// triggers gives the names of the triggers on the table of v0.2.
func triggers(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rs, err := db.Query(`SELECT name FROM main.sqlite_schema WHERE type = 'trigger' AND tbl_name = 'liustack_queue' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out []string
	for rs.Next() {
		var s string
		if err := rs.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// v02Keep is how long v0.2 keeps a key once its message is confirmed.
const v02Keep = 7 * 24 * time.Hour

// makeV02 makes the table of v0.2 in db, as New of v0.2 did.
func makeV02(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, s := range v02Schema {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
}

// v02Schemas gives the statements that make the table of v0.2 and its
// indexes, as the database has them: not its triggers.
func v02Schemas(t *testing.T, db *sql.DB) string {
	t.Helper()
	rs, err := db.Query(`SELECT sql FROM main.sqlite_schema WHERE tbl_name = 'liustack_queue' AND type <> 'trigger' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out []string
	for rs.Next() {
		var s string
		if err := rs.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, "\n")
}

// push adds a message as Push of v0.2 does, due at runAt, and gives its ID.
func push(t *testing.T, db *sql.DB, queue, body string, runAt time.Time, key string) int64 {
	t.Helper()
	var k any
	if key != "" {
		k = key
	}
	res, err := db.Exec(v02Push, queue, []byte(body), ms(runAt), k, ms(time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// v02Do runs a statement of v0.2 and gives how many rows it changed.
func v02Do(t *testing.T, db *sql.DB, query string, args ...any) int64 {
	t.Helper()
	res, err := db.Exec(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// claim takes message id as a Pop of v0.2 does, with token, until the hold
// ends at until, and fails the test if it could not.
func claim(t *testing.T, db *sql.DB, id, token int64, until time.Time) {
	t.Helper()
	var state int
	var old int64
	if err := db.QueryRow(`SELECT state, token FROM `+v02+` WHERE id = ?`, id).Scan(&state, &old); err != nil {
		t.Fatal(err)
	}
	if n := v02Do(t, db, v02Claim, ms(until), token, id, old, state, ms(time.Now())); n != 1 {
		t.Fatalf("v0.2 could not take message %d", id)
	}
}

// v02Left gives the IDs of the rows of the table of v0.2.
func v02Left(t *testing.T, db *sql.DB) []int64 {
	t.Helper()
	rs, err := db.Query(`SELECT id FROM ` + v02 + ` ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out []int64
	for rs.Next() {
		var id int64
		if err := rs.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, id)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// moved is a message of the table of v0.3, with what the move gives it.
type moved struct {
	row
	deadAt      sql.NullInt64
	deadAttempt int
}

// movedRows gives the rows of the table of v0.3 where cond holds, by body,
// or by key for those with no body.
func movedRows(t *testing.T, db *sql.DB, cond string, args ...any) map[string][]moved {
	t.Helper()
	out := map[string][]moved{}
	for _, r := range rowsOf(t, db, defaultTable, cond, args...) {
		m := moved{row: r}
		if err := db.QueryRow(`SELECT dead_at, dead_attempt FROM `+defaultTable+` WHERE id = ?`, r.id).Scan(&m.deadAt, &m.deadAttempt); err != nil {
			t.Fatal(err)
		}
		name := string(r.body)
		if name == "" {
			name = "key " + r.key.String
		}
		out[name] = append(out[name], m)
	}
	return out
}

// New moves the messages of the queue from the table of v0.2: those that
// wait, delayed or not, and those whose hold ended, become messages that
// wait, with their takes and their error. A message confirmed and kept for
// its key is kept for it as long as v0.2 would. A dead one is dead from
// the move on. A message held by a process of v0.2 stays, and so do those
// of other queues.
func TestMigrate(t *testing.T) {
	db := openDB(t)
	makeV02(t, db)
	now := time.Now()
	waiting := push(t, db, "jobs", "waiting", now.Add(-time.Minute), "")
	delayed := push(t, db, "jobs", "delayed", now.Add(time.Hour), "")
	retried := push(t, db, "jobs", "retried", now.Add(-time.Minute), "")
	claim(t, db, retried, 11, now.Add(time.Minute))
	if v02Do(t, db, v02Retry, 10, ms(now.Add(time.Hour)), "boom", ms(now), retried, 11) != 1 {
		t.Fatal("v0.2 could not retry")
	}
	held := push(t, db, "jobs", "held", now.Add(-time.Minute), "")
	claim(t, db, held, 12, now.Add(time.Hour))
	ended := push(t, db, "jobs", "ended", now.Add(-time.Minute), "")
	claim(t, db, ended, 13, now.Add(-time.Second))
	acked := push(t, db, "jobs", "acked", now.Add(-time.Minute), "k1")
	claim(t, db, acked, 14, now.Add(time.Minute))
	ackedAt := now.Add(-time.Hour)
	if v02Do(t, db, v02AckKeep, ms(ackedAt.Add(v02Keep)), ms(ackedAt), acked, 14) != 1 {
		t.Fatal("v0.2 could not confirm")
	}
	gone := push(t, db, "jobs", "gone", now.Add(-time.Minute), "k2")
	claim(t, db, gone, 15, now.Add(time.Minute))
	if v02Do(t, db, v02AckKeep, ms(now.Add(-time.Millisecond)), ms(now.Add(-v02Keep)), gone, 15) != 1 {
		t.Fatal("v0.2 could not confirm")
	}
	dead := push(t, db, "jobs", "dead", now.Add(-time.Minute), "k3")
	claim(t, db, dead, 16, now.Add(time.Minute))
	if v02Do(t, db, v02Fail, "bad", ms(now), dead, 16) != 1 {
		t.Fatal("v0.2 could not fail")
	}
	keyed := push(t, db, "jobs", "keyed", now.Add(-time.Minute), "k4")
	other := push(t, db, "other", "of another queue", now.Add(-time.Minute), "")
	created := map[int64]int64{}
	for _, id := range []int64{waiting, delayed, retried, ended, dead, keyed} {
		var at int64
		if err := db.QueryRow(`SELECT created_at FROM `+v02+` WHERE id = ?`, id).Scan(&at); err != nil {
			t.Fatal(err)
		}
		created[id] = at
	}
	schema := v02Schemas(t, db)

	start := time.Now()
	newQueue(t, db, "jobs")
	end := time.Now()
	if left := v02Left(t, db); fmt.Sprint(left) != fmt.Sprint([]int64{held, other}) {
		t.Fatalf("left in the table of v0.2: %v, want %v (held, of another queue)", left, []int64{held, other})
	}
	if s := v02Schemas(t, db); s != schema {
		t.Fatalf("the table of v0.2 changed:\n%s\nwas\n%s", s, schema)
	}
	if tr := triggers(t, db); !slices.Equal(tr, v02Triggers) {
		t.Fatalf("triggers %v, want %v", tr, v02Triggers)
	}
	rows := movedRows(t, db, "1")
	if len(rows) != 7 {
		t.Fatalf("moved %d messages, want 7: %+v", len(rows), rows)
	}
	for name, want := range map[string]struct {
		state, attempt int
		runAt          int64
		err, key       string
		from           int64
	}{
		"waiting": {stateWaiting, 0, ms(now.Add(-time.Minute)), "", "", waiting},
		"delayed": {stateWaiting, 0, ms(now.Add(time.Hour)), "", "", delayed},
		"retried": {stateWaiting, 1, ms(now.Add(time.Hour)), "boom", "", retried},
		"ended":   {stateWaiting, 1, ms(now.Add(-time.Second)), leaseEnded, "", ended},
		"keyed":   {stateWaiting, 0, ms(now.Add(-time.Minute)), "", "k4", keyed},
	} {
		rs := rows[name]
		if len(rs) != 1 {
			t.Fatalf("%s: %+v, want one row", name, rs)
		}
		r := rs[0]
		if r.id != want.from || r.queue != "jobs" || r.sub != "" || r.state != want.state || r.attempt != want.attempt || r.runAt != want.runAt ||
			r.err.String != want.err || r.err.Valid != (want.err != "") || r.key.String != want.key || r.publishedAt != created[want.from] ||
			r.deadAt.Valid || r.deadAttempt != 0 {
			t.Errorf("%s: %+v, want %+v", name, r, want)
		}
	}
	if rs := rows["key k1"]; len(rs) != 1 || rs[0].id != acked || rs[0].state != stateDone || rs[0].runAt != ms(ackedAt.Add(v02Keep)) || len(rs[0].body) != 0 || rs[0].deadAt.Valid {
		t.Errorf("confirmed with a key: %+v, want it kept for the key until 7 days after it was confirmed", rs)
	}
	rs := rows["dead"]
	if len(rs) != 1 {
		t.Fatalf("dead: %+v, want one row", rs)
	}
	if r := rs[0]; r.id != dead || r.state != stateDead || r.attempt != 1 || r.err.String != "bad" || r.key.String != "k3" || r.publishedAt != created[dead] ||
		!r.deadAt.Valid || r.deadAt.Int64 < ms(start) || r.deadAt.Int64 > ms(end) || r.runAt != r.deadAt.Int64 || r.deadAttempt != 0 {
		t.Errorf("dead: %+v, want dead from the move on", r)
	}
	if _, ok := rows["key k2"]; ok {
		t.Error("a key v0.2 no longer kept was moved")
	}
}

// A queue that has named subscriptions gets a copy of each message moved
// for each of them. A New that declares the first of them moves the
// messages first, and they go to each, as the messages of the default
// subscription do.
func TestMigrateSubscriptions(t *testing.T) {
	for _, declared := range []bool{true, false} {
		t.Run(fmt.Sprint("declared=", declared), func(t *testing.T) {
			db := openDB(t)
			if declared {
				newQueue(t, db, "jobs", Subscriptions("a", "b"))
			}
			makeV02(t, db)
			now := time.Now()
			push(t, db, "jobs", "waiting", now.Add(-time.Minute), "")
			push(t, db, "jobs", "keyed", now.Add(-time.Minute), "k")
			retried := push(t, db, "jobs", "retried", now.Add(-time.Minute), "")
			claim(t, db, retried, 1, now.Add(time.Minute))
			if v02Do(t, db, v02Retry, 10, ms(now.Add(-time.Second)), "boom", ms(now), retried, 1) != 1 {
				t.Fatal("v0.2 could not retry")
			}
			ended := push(t, db, "jobs", "ended", now.Add(-time.Minute), "")
			claim(t, db, ended, 2, now.Add(-time.Second))
			dead := push(t, db, "jobs", "dead", now.Add(-time.Minute), "")
			claim(t, db, dead, 3, now.Add(time.Minute))
			if v02Do(t, db, v02Fail, "bad", ms(now), dead, 3) != 1 {
				t.Fatal("v0.2 could not fail")
			}
			newQueue(t, db, "jobs", Subscriptions("a", "b"))
			if left := v02Left(t, db); len(left) != 0 {
				t.Fatalf("left in the table of v0.2: %v", left)
			}
			for _, sub := range []string{"a", "b"} {
				rows := movedRows(t, db, "sub = ?", sub)
				if len(rows) != 5 {
					t.Errorf("%s: %+v, want 5 messages", sub, rows)
				}
				// As the first declaration hands them over: those not dead as
				// published, the dead ones as they are.
				for name, rs := range rows {
					state, attempt, err := stateWaiting, 0, ""
					if name == "dead" {
						state, attempt, err = stateDead, 1, "bad"
					}
					if len(rs) != 1 || rs[0].state != state || rs[0].attempt != attempt || rs[0].err.String != err || rs[0].err.Valid != (err != "") {
						t.Errorf("%s: %s: %+v, want state %d, attempt %d, error %q", sub, name, rs, state, attempt, err)
					}
				}
				if k := rows["keyed"]; len(k) != 1 || k[0].key.String != "k" {
					t.Errorf("%s: %+v, want the key", sub, k)
				}
			}
			if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE sub = ''`); n != 0 {
				t.Errorf("the default subscription has %d rows", n)
			}
		})
	}
}

// A transaction of the move writes up to a batch of rows: with two
// subscriptions, half a batch of messages, each copied twice.
func TestMigrateBatch(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs", Subscriptions("a", "b"), limited(func(l *limits) { l.batch = 4 }))
	makeV02(t, db)
	for i := range 5 {
		push(t, db, "jobs", fmt.Sprint(i), time.Now(), "")
	}
	moved, err := q.moveBatch(t.Context(), q.migrateSQL(), 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if left := v02Left(t, db); moved != 2 || len(left) != 3 || count(t, db, `SELECT count(*) FROM `+defaultTable) != 4 {
		t.Fatalf("a batch moved %d, left %v and wrote %d rows, want 2, 3 and 4", moved, left, count(t, db, `SELECT count(*) FROM `+defaultTable))
	}
	if err := q.migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if left := v02Left(t, db); len(left) != 0 || count(t, db, `SELECT count(*) FROM `+defaultTable) != 10 {
		t.Fatalf("left %v, want all moved", left)
	}
}

// What a process of v0.2 does after New is moved by the rounds of cleanup:
// a message it pushed, one whose hold ended, and one it confirmed with a
// key. A message it holds stays with it, and its Ack finds it.
func TestMigrateRounds(t *testing.T) {
	db := openDB(t)
	makeV02(t, db)
	q := newQueue(t, db, "jobs")
	now := time.Now()
	pushed := push(t, db, "jobs", "pushed", now, "")
	ends := push(t, db, "jobs", "ends", now, "")
	claim(t, db, ends, 1, now.Add(200*time.Millisecond))
	acked := push(t, db, "jobs", "acked", now, "k")
	claim(t, db, acked, 2, now.Add(time.Hour))
	deleted := push(t, db, "jobs", "deleted", now, "")
	claim(t, db, deleted, 3, now.Add(time.Hour))
	clean(t, q)
	if left := v02Left(t, db); fmt.Sprint(left) != fmt.Sprint([]int64{ends, acked, deleted}) {
		t.Fatalf("left in the table of v0.2: %v, want those held", left)
	}
	if v02Do(t, db, v02AckKeep, ms(now.Add(v02Keep)), ms(now), acked, 2) != 1 {
		t.Fatal("the Ack of v0.2, with a key, did not find its message")
	}
	if v02Do(t, db, v02AckDelete, deleted, 3) != 1 {
		t.Fatal("the Ack of v0.2 did not find its message")
	}
	time.Sleep(time.Until(now.Add(250 * time.Millisecond)))
	clean(t, q)
	if left := v02Left(t, db); len(left) != 0 {
		t.Fatalf("left in the table of v0.2: %v", left)
	}
	rows := movedRows(t, db, "1")
	if len(rows) != 3 || len(rows["pushed"]) != 1 || len(rows["ends"]) != 1 || rows["ends"][0].attempt != 1 ||
		len(rows["key k"]) != 1 || rows["key k"][0].state != stateDone {
		t.Fatalf("moved %+v, want pushed, ends taken once, and the key of acked", rows)
	}
	// The ones moved are not to be had by v0.2 any more.
	if n := v02Do(t, db, v02Claim, ms(now.Add(time.Hour)), 9, pushed, 0, 0, ms(time.Now())); n != 0 {
		t.Fatal("v0.2 took a message that was moved")
	}
}

// The processes of v0.3 that move the messages at once, and those of v0.2
// that push, take and confirm them meanwhile, as in a rolling upgrade: each
// message is handled by v0.2 or moved, once, and each Ack of v0.2 finds its
// message. The keys of v0.2 are marked while its table has them, and no
// longer once it is empty.
func TestMigrateConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	db := openPath(t, path)
	makeV02(t, db)
	small := limited(func(l *limits) { l.batch = 7 })
	const n = 400
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var handled []string
	pushed := make(chan struct{})
	wg.Go(func() {
		defer close(pushed)
		for i := range n {
			var key any
			if i%3 == 0 {
				key = fmt.Sprint("k", i)
			}
			if _, err := db.Exec(v02Push, "jobs", []byte(fmt.Sprint("m", i)), ms(time.Now()), key, ms(time.Now())); err != nil {
				t.Error(err)
				return
			}
		}
	})
	for c := range 2 {
		wg.Go(func() {
			for token := int64(c*1_000_000 + 1); ctx.Err() == nil; token++ {
				now := time.Now()
				var id, old int64
				var state, attempt int
				err := db.QueryRow(v02Probe, "jobs", ms(now), 1).Scan(&id, &state, &attempt, &old)
				if err == sql.ErrNoRows {
					time.Sleep(time.Millisecond)
					continue
				}
				if err != nil {
					t.Error(err)
					return
				}
				res, err := db.Exec(v02Claim, ms(now.Add(time.Minute)), token, id, old, state, ms(now))
				if err != nil {
					t.Error(err)
					return
				}
				if k, _ := res.RowsAffected(); k == 0 {
					continue
				}
				var body []byte
				var keyed bool
				if err := db.QueryRow(v02Body, id, token).Scan(&body, &keyed); err != nil {
					t.Errorf("v0.2 took message %d and could not read it: %v", id, err)
					return
				}
				switch {
				case token%5 == 0:
					// Given back with Release: taken again, or moved.
					if v02Do(t, db, v02Release, ms(time.Now()), id, token) != 1 {
						t.Errorf("the Release of v0.2 did not find message %d", id)
						return
					}
					continue
				case token%7 == 0:
					// The process dies: the hold ends, and the message
					// moves, with the take counted.
					if v02Do(t, db, `UPDATE `+v02+` SET run_at = ?1 WHERE id = ?2 AND token = ?3`, ms(time.Now().Add(20*time.Millisecond)), id, token) != 1 {
						t.Errorf("message %d is no longer held", id)
						return
					}
					continue
				}
				if keyed {
					res, err = db.Exec(v02AckKeep, ms(time.Now().Add(v02Keep)), ms(time.Now()), id, token)
				} else {
					res, err = db.Exec(v02AckDelete, id, token)
				}
				if err != nil {
					t.Error(err)
					return
				}
				if k, _ := res.RowsAffected(); k != 1 {
					t.Errorf("the Ack of v0.2 did not find message %d", id)
					return
				}
				mu.Lock()
				handled = append(handled, string(body))
				mu.Unlock()
			}
		})
	}
	for range 3 {
		mdb := openPath(t, path)
		wg.Go(func() {
			q, err := New(ctx, mdb, "jobs", small)
			if err != nil {
				t.Error(err)
				return
			}
			for ctx.Err() == nil {
				if err := q.migrate(ctx); err != nil && ctx.Err() == nil {
					t.Error(err)
					return
				}
			}
		})
	}
	<-pushed
	eventually(t, 10*time.Second, "the table of v0.2 is empty", func() bool { return len(v02Left(t, db)) == 0 })
	cancel()
	wg.Wait()
	byV02 := len(handled)
	// Those v0.2 confirmed with a key moved as what is kept for it.
	for _, r := range rowsOf(t, db, defaultTable, "state <> 2") {
		handled = append(handled, string(r.body))
	}
	if m := marks(t, db, "jobs"); len(m) != 0 {
		t.Errorf("the table of the queue holds keys %v for v0.2, which has none", m)
	}
	t.Logf("%d handled by v0.2, %d moved", byV02, len(handled)-byV02)
	if len(handled) == byV02 {
		t.Fatal("no message was moved")
	}
	slices.Sort(handled)
	var want []string
	for i := range n {
		want = append(want, fmt.Sprint("m", i))
	}
	slices.Sort(want)
	if !slices.Equal(handled, want) {
		t.Fatalf("%d messages handled by v0.2 or moved, want each of the %d once", len(handled), n)
	}
}

// A message moved whose key the queue has already, published by a process
// of v0.3 as v0.2 had it too, is not moved: the queue lets in one message
// with a key.
func TestMigrateKeyTaken(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "of v0.3", Dedup("k"))
	makeV02(t, db)
	push(t, db, "jobs", "of v0.2", time.Now(), "k")
	clean(t, q)
	if left := v02Left(t, db); len(left) != 0 {
		t.Fatalf("left in the table of v0.2: %v", left)
	}
	if rs := rowsOf(t, db, defaultTable, "1"); len(rs) != 1 || string(rs[0].body) != "of v0.3" {
		t.Fatalf("rows %+v, want the message of v0.3 only", rs)
	}
}

// A dead message moves also when the queue has its key: it was not
// handled, and someone may want to see it, or requeue it.
func TestMigrateDeadKeyTaken(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "of v0.3", Dedup("k"))
	makeV02(t, db)
	now := time.Now()
	id := push(t, db, "jobs", "dead of v0.2", now, "k")
	claim(t, db, id, 1, now.Add(time.Minute))
	if v02Do(t, db, v02Fail, "bad", ms(now), id, 1) != 1 {
		t.Fatal("v0.2 could not fail")
	}
	clean(t, q)
	if left := v02Left(t, db); len(left) != 0 {
		t.Fatalf("left in the table of v0.2: %v", left)
	}
	rows := movedRows(t, db, "1")
	if d := rows["dead of v0.2"]; len(rows) != 2 || len(rows["of v0.3"]) != 1 || len(d) != 1 || d[0].state != stateDead || d[0].err.String != "bad" {
		t.Fatalf("rows %+v, want the message of v0.3 and the dead one of v0.2", rows)
	}
}

// The default table, made where the table of v0.2 is, gives IDs 2³² past
// the last that v0.2 gave: none is one that v0.2 gave, or gives while the
// two versions run. A table made with none of v0.2, or another table, gives
// IDs from 1.
func TestMigrateIDs(t *testing.T) {
	db := openDB(t)
	makeV02(t, db)
	push(t, db, "jobs", "a", time.Now(), "")
	push(t, db, "jobs", "b", time.Now(), "")
	// v0.2 gave IDs up to 40, and the messages 3 to 40 are gone.
	if _, err := db.Exec(`UPDATE main.sqlite_sequence SET seq = 40 WHERE name = 'liustack_queue'`); err != nil {
		t.Fatal(err)
	}
	q := newQueue(t, db, "other")
	publish(t, q, "of v0.3")
	billing := newQueue(t, db, "other", Table("billing"))
	publish(t, billing, "of v0.3")
	if rs := rowsOf(t, db, defaultTable, "queue = 'other'"); len(rs) != 1 || rs[0].id != 40+1<<32+1 {
		t.Fatalf("rows %+v, want ID %d", rs, 40+1<<32+1)
	}
	if rs := rowsOf(t, db, "billing", "1"); len(rs) != 1 || rs[0].id != 1 {
		t.Fatalf("rows of billing %+v, want ID 1", rs)
	}
	fresh := newQueue(t, openDB(t), "jobs")
	publish(t, fresh, "of v0.3")
	if rs := rowsOf(t, fresh.db, defaultTable, "1"); len(rs) != 1 || rs[0].id != 1 {
		t.Fatalf("rows with no table of v0.2 %+v, want ID 1", rs)
	}
}

// So it is when v0.2 was given Table("LIUSTACK_QUEUE"): SQLite takes it
// for liustack_queue, and keeps the last ID it gave under the name in that
// case.
func TestMigrateIDsUpperCase(t *testing.T) {
	db := openDB(t)
	for _, s := range v02Schema {
		if _, err := db.Exec(strings.Replace(s, v02+" ", "main.LIUSTACK_QUEUE ", 1)); err != nil {
			t.Fatal(err)
		}
	}
	push(t, db, "jobs", "a", time.Now(), "")
	push(t, db, "jobs", "b", time.Now(), "")
	// v0.2 gave IDs up to 40, and the messages 3 to 40 are gone.
	if n := v02Do(t, db, `UPDATE main.sqlite_sequence SET seq = 40 WHERE name = 'LIUSTACK_QUEUE'`); n != 1 {
		t.Fatalf("%d rows of sqlite_sequence for LIUSTACK_QUEUE", n)
	}
	q := newQueue(t, db, "other")
	publish(t, q, "of v0.3")
	if rs := rowsOf(t, db, defaultTable, "queue = 'other'"); len(rs) != 1 || rs[0].id != 40+1<<32+1 {
		t.Fatalf("rows %+v, want ID %d", rs, 40+1<<32+1)
	}
}

// A message moved to the default subscription keeps the ID v0.2 gave it, so
// that a handler that keys its work by the ID sees the message it ran. One
// whose ID the table has, as when the table of v0.2 was made again, gets a
// new one.
func TestMigrateKeepsIDs(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	publish(t, q, "of v0.3 1")
	publish(t, q, "of v0.3 2")
	makeV02(t, db)
	var ids []int64
	for i := range 3 {
		ids = append(ids, push(t, db, "jobs", fmt.Sprint("of v0.2 ", i+1), time.Now(), ""))
	}
	if fmt.Sprint(ids) != "[1 2 3]" {
		t.Fatalf("v0.2 gave IDs %v", ids)
	}
	clean(t, q)
	got := map[string]int64{}
	for _, r := range rowsOf(t, db, defaultTable, "1") {
		got[string(r.body)] = r.id
	}
	if len(got) != 5 || got["of v0.3 1"] != 1 || got["of v0.3 2"] != 2 || got["of v0.2 3"] != 3 || got["of v0.2 1"] <= 3 || got["of v0.2 2"] <= 3 {
		t.Fatalf("IDs %v, want those of v0.3 and of v0.2 3 kept, and new ones for the others", got)
	}
	if left := v02Left(t, db); len(left) != 0 {
		t.Fatalf("left in the table of v0.2: %v", left)
	}

	// Made beside the table of v0.2, the table has none of its IDs.
	db = openDB(t)
	makeV02(t, db)
	id := push(t, db, "jobs", "x", time.Now(), "")
	newQueue(t, db, "jobs")
	if rs := rowsOf(t, db, defaultTable, "1"); len(rs) != 1 || rs[0].id != id {
		t.Fatalf("rows %+v, want ID %d", rs, id)
	}
}

// Only a queue on the default table gets the messages of the table of v0.2
// when it was given no Table: a queue of the same name on another table is
// another queue.
func TestMigrateOtherTable(t *testing.T) {
	db := openDB(t)
	makeV02(t, db)
	id := push(t, db, "jobs", "x", time.Now(), "")
	q := newQueue(t, db, "jobs", Table("billing"))
	clean(t, q)
	if left := v02Left(t, db); fmt.Sprint(left) != fmt.Sprint([]int64{id}) {
		t.Fatalf("left in the table of v0.2: %v, want %d", left, id)
	}
	if n := count(t, db, `SELECT count(*) FROM billing`); n != 0 {
		t.Fatalf("billing has %d rows", n)
	}
	if tr := triggers(t, db); len(tr) != 0 {
		t.Fatalf("triggers %v on the table of v0.2", tr)
	}
}

// A queue given a table of v0.2 with Table fails with why: this version
// keeps its messages in a table of another name, and only those of the
// table of v0.2 when it was given no Table move by themselves. The table
// is left as it was.
func TestMigrateTableV02(t *testing.T) {
	db := openDB(t)
	makeV02(t, db)
	push(t, db, "jobs", "x", time.Now(), "")
	schema := v02Schemas(t, db)
	_, err := New(t.Context(), db, "jobs", Table("liustack_queue"))
	if err == nil || !strings.Contains(err.Error(), "v0.2") || !strings.Contains(err.Error(), "Table") {
		t.Fatalf("New with the table of v0.2: %v, want why", err)
	}
	if s := v02Schemas(t, db); s != schema || len(triggers(t, db)) != 0 {
		t.Fatalf("the table of v0.2 changed:\n%s\nwas\n%s\ntriggers %v", s, schema, triggers(t, db))
	}
	if left := v02Left(t, db); len(left) != 1 {
		t.Fatalf("left in the table of v0.2: %v", left)
	}
}

// v02Held pushes a message with key as Push of v0.2 does, and takes it as a
// Pop of v0.2 does, with token 1 for an hour: it stays in the table of
// v0.2. It gives its ID.
func v02Held(t *testing.T, db *sql.DB, queue, key string) int64 {
	t.Helper()
	if !v02PushKey(t, db, queue, "held by v0.2", key) {
		t.Fatalf("v0.2 could not push key %s", key)
	}
	var id int64
	if err := db.QueryRow(`SELECT id FROM `+v02+` WHERE queue = ? AND dedup_key = ?`, queue, key).Scan(&id); err != nil {
		t.Fatal(err)
	}
	claim(t, db, id, 1, time.Now().Add(time.Hour))
	return id
}

// published says how many rows of the table of the queue have body.
func published(t *testing.T, db *sql.DB, body string) int {
	t.Helper()
	return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE body = ?`, []byte(body))
}

// v02Triggers is what triggers gives once New put them on the table of v0.2.
var v02Triggers = []string{"_liustack_queue_v02_mark", "_liustack_queue_v02_skip", "_liustack_queue_v02_state", "_liustack_queue_v02_unmark"}

// While the queue has a key, as a message published with it, Push of v0.2
// with the key pushes nothing and returns nil, as it does for a key the
// table of v0.2 has. A key the queue keeps no more is free, and so is the
// key of another queue. So it is once both processes start again.
func TestV02PushKeyTaken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	db := openPath(t, path)
	makeV02(t, db)
	q := newQueue(t, db, "jobs")
	publish(t, q, "of v0.3", Dedup("waits"))
	put(t, db, "jobs", "", stateDone, time.Now().Add(time.Hour), "kept")
	put(t, db, "jobs", "", stateDead, time.Now(), "dead")
	expired(t, db, "expired")
	for i, db := range []*sql.DB{db, openPath(t, path)} {
		if i == 1 {
			// Both processes started again, as New of each does.
			makeV02(t, db)
			newQueue(t, db, "jobs")
		}
		for _, k := range []string{"waits", "kept", "dead"} {
			if v02PushKey(t, db, "jobs", "of v0.2", k) {
				t.Errorf("v0.2 pushed key %s, which the queue has", k)
			}
		}
	}
	if !v02PushKey(t, db, "jobs", "of v0.2", "expired") || !v02PushKey(t, db, "other", "of v0.2", "waits") {
		t.Error("v0.2 did not push a key the queue does not have")
	}
	if left := v02Left(t, db); len(left) != 2 {
		t.Fatalf("left in the table of v0.2: %v, want the two pushed", left)
	}
	if m := marks(t, db, "jobs"); fmt.Sprint(m) != "[expired]" {
		t.Errorf("the table of the queue holds keys %v for v0.2, want [expired]", m)
	}
	if m := marks(t, db, "other"); fmt.Sprint(m) != "[waits]" {
		t.Errorf("the table of the queue holds keys %v of other for v0.2, want [waits]", m)
	}
}

// While v0.2 has a key in its table, in a message that waits, is held, was
// confirmed and keeps its key, or is dead, Publish and PublishTx with the
// key publish nothing, as for a key the queue has. So it is for a message
// v0.2 held as New began, and once both processes start again.
func TestPublishKeyTakenByV02(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	db := openPath(t, path)
	makeV02(t, db)
	v02Held(t, db, "jobs", "before")
	q := newQueue(t, db, "jobs")
	now := time.Now()
	push(t, db, "jobs", "waits", now, "waits")
	v02Held(t, db, "jobs", "held")
	acked := v02Held(t, db, "jobs", "acked")
	if v02Do(t, db, v02AckKeep, ms(now.Add(v02Keep)), ms(now), acked, 1) != 1 {
		t.Fatal("v0.2 could not confirm")
	}
	dead := v02Held(t, db, "jobs", "dead")
	if v02Do(t, db, v02Fail, "bad", ms(now), dead, 1) != 1 {
		t.Fatal("v0.2 could not fail")
	}
	for i, db := range []*sql.DB{db, openPath(t, path)} {
		q := q
		if i == 1 {
			makeV02(t, db)
			q = newQueue(t, db, "jobs")
		}
		for _, k := range []string{"before", "waits", "held", "acked", "dead"} {
			if err := q.Publish(t.Context(), []byte("of v0.3"), Dedup(k)); err != nil {
				t.Fatal(err)
			}
			func() {
				tx, err := db.Begin()
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if err := q.PublishTx(t.Context(), tx, []byte("of v0.3"), Dedup(k)); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}()
		}
		if n := published(t, db, "of v0.3"); n != 0 {
			t.Fatalf("published %d messages with keys v0.2 has", n)
		}
	}
	publish(t, q, "of v0.3", Dedup("free"))
	if n := published(t, db, "of v0.3"); n != 1 {
		t.Fatalf("published %d messages with a key no one has, want 1", n)
	}
}

// A table of v0.2 made after New gets its triggers in the next round of
// cleanup, with the keys it has then.
func TestV02TableAfterNew(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	makeV02(t, db)
	v02Held(t, db, "jobs", "held")
	clean(t, q)
	if tr := triggers(t, db); !slices.Equal(tr, v02Triggers) {
		t.Fatalf("triggers %v, want %v", tr, v02Triggers)
	}
	publish(t, q, "of v0.3", Dedup("held"))
	publish(t, q, "of v0.3", Dedup("mine"))
	if n := published(t, db, "of v0.3"); n != 1 {
		t.Fatalf("published %d messages, want the one with a key v0.2 does not have", n)
	}
	if v02PushKey(t, db, "jobs", "of v0.2", "mine") {
		t.Error("v0.2 pushed a key the queue has")
	}
	if m := marks(t, db, "jobs"); fmt.Sprint(m) != "[held]" {
		t.Errorf("the table of the queue holds keys %v for v0.2, want [held]", m)
	}
}

// Dropping the table of v0.2 runs no trigger: the next round of cleanup
// deletes the keys that the table of the queue held for it, a batch at a
// time. Those of another queue go with its own rounds, or once a table of
// v0.2 is made again.
func TestV02TableDropped(t *testing.T) {
	db := openDB(t)
	makeV02(t, db)
	q := newQueue(t, db, "jobs", limited(func(l *limits) { l.batch = 2 }))
	for i := range 5 {
		v02Held(t, db, "jobs", fmt.Sprint("k", i))
	}
	v02Held(t, db, "other", "k0")
	if _, err := db.Exec(`DROP TABLE ` + v02); err != nil {
		t.Fatal(err)
	}
	if m := marks(t, db, "jobs"); len(m) != 5 {
		t.Fatalf("the table of the queue holds keys %v for v0.2, want 5", m)
	}
	clean(t, q)
	if m := marks(t, db, "jobs"); len(m) != 0 {
		t.Fatalf("the table of the queue holds keys %v for v0.2, which is dropped", m)
	}
	if m := marks(t, db, "other"); fmt.Sprint(m) != "[k0]" {
		t.Fatalf("the table of the queue holds keys %v of other for v0.2, want [k0] until a round of other", m)
	}
	publish(t, q, "of v0.3", Dedup("k0"))
	if n := published(t, db, "of v0.3"); n != 1 {
		t.Fatalf("published %d messages, want 1", n)
	}
	// Made again, as by New of v0.2.
	makeV02(t, db)
	clean(t, q)
	if tr := triggers(t, db); !slices.Equal(tr, v02Triggers) {
		t.Fatalf("triggers %v, want %v", tr, v02Triggers)
	}
	if m := marks(t, db, "other"); len(m) != 0 {
		t.Fatalf("the table of the queue holds keys %v of other for a table of v0.2 with none", m)
	}
}

// Putting the triggers on a table of v0.2 made again deletes, in the same
// transaction, the marks that the table dropped before left: those of keys
// the new table does not have. A row that v0.2 deletes before has no
// trigger to delete its mark, and one it deletes after has.
func TestAddTriggersUnmarksStale(t *testing.T) {
	db := openDB(t)
	makeV02(t, db)
	q := newQueue(t, db, "jobs")
	v02Held(t, db, "jobs", "gone")
	v02Held(t, db, "jobs", "kept")
	if _, err := db.Exec(`DROP TABLE ` + v02); err != nil {
		t.Fatal(err)
	}
	makeV02(t, db)
	v02Held(t, db, "jobs", "kept")
	if m := marks(t, db, "jobs"); fmt.Sprint(m) != "[gone kept]" {
		t.Fatalf("the table of the queue holds keys %v for v0.2, want [gone kept]", m)
	}
	if err := q.addTriggers(t.Context(), q.markSQL()); err != nil {
		t.Fatal(err)
	}
	if m := marks(t, db, "jobs"); fmt.Sprint(m) != "[kept]" {
		t.Fatalf("the table of the queue holds keys %v for v0.2, want [kept]", m)
	}
}

// Putting the triggers on writes nothing else, however many rows with keys
// the table of v0.2 has. The move of a queue then marks the rows of the
// queue that v0.2 holds, a batch at a time, and takes the others, which
// wait, were confirmed and keep their keys, or are dead, with their keys:
// Publish with any of the keys publishes nothing, and neither does Push of
// v0.2. The rows of another queue are marked by the New of that queue.
func TestAddTriggersMarksHeld(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs", limited(func(l *limits) { l.batch = 4 }))
	makeV02(t, db)
	now := time.Now()
	var keys []string
	for i := range 5 {
		w, a, d := fmt.Sprint("w", i), fmt.Sprint("a", i), fmt.Sprint("d", i)
		push(t, db, "jobs", w, now, w)
		acked := push(t, db, "jobs", a, now, a)
		claim(t, db, acked, 1, now.Add(time.Minute))
		dead := push(t, db, "jobs", d, now, d)
		claim(t, db, dead, 1, now.Add(time.Minute))
		if v02Do(t, db, v02AckKeep, ms(now.Add(v02Keep)), ms(now), acked, 1) != 1 || v02Do(t, db, v02Fail, "bad", ms(now), dead, 1) != 1 {
			t.Fatal("v0.2 could not confirm or fail")
		}
		keys = append(keys, w, a, d)
	}
	var held, heldKeys []string
	var left []int64
	for i := range 6 {
		k := fmt.Sprint("h", i)
		left = append(left, v02Held(t, db, "jobs", k))
		held, heldKeys = append(held, k), append(heldKeys, k)
	}
	left = append(left, v02Held(t, db, "other", "h0"))
	m := q.markSQL()
	if err := q.addTriggers(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if tr := triggers(t, db); !slices.Equal(tr, v02Triggers) {
		t.Fatalf("triggers %v, want %v", tr, v02Triggers)
	}
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable); n != 0 {
		t.Fatalf("putting the triggers on wrote %d rows, want none", n)
	}
	// A write marks a batch of them at most.
	if n, err := changed(db.Exec(m.markHeld, "jobs", 4)); err != nil || n != 4 {
		t.Fatalf("a batch marked %d: %v, want 4", n, err)
	}
	clean(t, q)
	if l := v02Left(t, db); fmt.Sprint(l) != fmt.Sprint(left) {
		t.Fatalf("left in the table of v0.2: %v, want those held %v", l, left)
	}
	if mk := marks(t, db, "jobs"); fmt.Sprint(mk) != fmt.Sprint(held) {
		t.Fatalf("the table of the queue holds keys %v for v0.2, want %v", mk, held)
	}
	if mk := marks(t, db, "other"); len(mk) != 0 {
		t.Fatalf("the table of the queue holds keys %v of other for v0.2, want none before its New", mk)
	}
	for _, k := range append(keys, heldKeys...) {
		publish(t, q, "of v0.3", Dedup(k))
	}
	if n := published(t, db, "of v0.3"); n != 0 {
		t.Fatalf("published %d messages with keys v0.2 has or had", n)
	}
	for _, k := range keys {
		if v02PushKey(t, db, "jobs", "of v0.2", k) {
			t.Errorf("v0.2 pushed key %s of a message moved", k)
		}
	}
	other := newQueue(t, db, "other")
	if mk := marks(t, db, "other"); fmt.Sprint(mk) != "[h0]" {
		t.Fatalf("the table of the queue holds keys %v of other for v0.2, want [h0]", mk)
	}
	publish(t, other, "of v0.3", Dedup("h0"))
	if n := published(t, db, "of v0.3"); n != 0 {
		t.Fatal("published a key of other that v0.2 holds")
	}
}

// A message that v0.2 held as the triggers were put on, and confirms before
// it is marked, has its key kept as v0.2 keeps it.
func TestV02AckBeforeMark(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	makeV02(t, db)
	id := v02Held(t, db, "jobs", "k")
	if err := q.addTriggers(t.Context(), q.markSQL()); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if v02Do(t, db, v02AckKeep, ms(now.Add(v02Keep)), ms(now), id, 1) != 1 {
		t.Fatal("v0.2 could not confirm")
	}
	if rs := rowsOf(t, db, defaultTable, "1"); len(rs) != 1 || rs[0].key.String != "k" || rs[0].state != stateDone || rs[0].runAt != ms(now.Add(v02Keep)) {
		t.Fatalf("rows %+v, want the key kept until v0.2 lets it go", rs)
	}
	publish(t, q, "of v0.3", Dedup("k"))
	if n := published(t, db, "of v0.3"); n != 0 {
		t.Fatal("published a key v0.2 keeps")
	}
}

// A message with a key that waits as the triggers are put on is not marked:
// the move takes it before New returns. When v0.2 takes it first, between
// two batches of the move, it is marked as it is taken, so that Publish
// with its key publishes nothing while v0.2 holds it.
func TestV02TakesDuringMove(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs", limited(func(l *limits) { l.batch = 1 }))
	makeV02(t, db)
	push(t, db, "jobs", "first", time.Now().Add(-time.Second), "")
	id := push(t, db, "jobs", "of v0.2", time.Now(), "k")
	// A Pop of v0.2 that takes it as the first batch moves the first
	// message.
	if _, err := db.Exec(fmt.Sprintf(`CREATE TRIGGER main.pop AFTER INSERT ON %s WHEN NEW.body = CAST('first' AS BLOB)
		BEGIN UPDATE liustack_queue SET state = 1, token = 9, attempt = attempt + 1, run_at = %d WHERE id = %d; END`,
		defaultTable, ms(time.Now().Add(time.Hour)), id)); err != nil {
		t.Fatal(err)
	}
	clean(t, q)
	if left := v02Left(t, db); fmt.Sprint(left) != fmt.Sprint([]int64{id}) {
		t.Fatalf("left in the table of v0.2: %v, want %d, held", left, id)
	}
	if m := marks(t, db, "jobs"); fmt.Sprint(m) != "[k]" {
		t.Fatalf("the table of the queue holds keys %v for v0.2, want [k]", m)
	}
	publish(t, q, "of v0.3", Dedup("k"))
	if n := published(t, db, "of v0.3"); n != 0 {
		t.Fatal("published the key of a message v0.2 holds")
	}
}

// A dead message that v0.2 requeues after the move went past the messages
// that wait, and before it reached the dead ones, is marked as it is
// requeued: Publish with its key publishes nothing until the next round
// moves it.
func TestV02RequeueDuringMove(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs", limited(func(l *limits) { l.batch = 1 }))
	makeV02(t, db)
	now := time.Now()
	dead := push(t, db, "jobs", "dead", now, "k")
	acked := push(t, db, "jobs", "acked", now, "a")
	claim(t, db, dead, 1, now.Add(time.Minute))
	claim(t, db, acked, 1, now.Add(time.Minute))
	if v02Do(t, db, v02Fail, "bad", ms(now), dead, 1) != 1 || v02Do(t, db, v02AckKeep, ms(now.Add(v02Keep)), ms(now), acked, 1) != 1 {
		t.Fatal("v0.2 could not fail or confirm")
	}
	// v0.2 requeues it as the move copies the confirmed one.
	if _, err := db.Exec(fmt.Sprintf(`CREATE TRIGGER main.requeue AFTER INSERT ON %s WHEN NEW.dedup_key = 'a' AND NEW.state = 2
		BEGIN UPDATE liustack_queue SET state = 0, attempt = 0, run_at = 0, error = NULL, ended_at = NULL WHERE id = %d AND state = 3; END`,
		defaultTable, dead)); err != nil {
		t.Fatal(err)
	}
	clean(t, q)
	if left := v02Left(t, db); fmt.Sprint(left) != fmt.Sprint([]int64{dead}) {
		t.Fatalf("left in the table of v0.2: %v, want %d, requeued", left, dead)
	}
	publish(t, q, "of v0.3", Dedup("k"))
	if n := published(t, db, "of v0.3"); n != 0 {
		t.Fatal("published the key of a message v0.2 requeued")
	}
	// Requeued as the docs of v0.2 do it, outside the move.
	dead = v02Held(t, db, "jobs", "k2")
	if v02Do(t, db, v02Fail, "bad", ms(now), dead, 1) != 1 || v02Do(t, db, v02Requeue, dead) != 1 {
		t.Fatal("v0.2 could not fail and requeue")
	}
	if m := marks(t, db, "jobs"); fmt.Sprint(m) != "[k k2]" {
		t.Fatalf("the table of the queue holds keys %v for v0.2, want [k k2]", m)
	}
}

// A message that v0.2 holds and confirms keeps its key until v0.2 lets it
// go, and no longer, as in v0.2: then Publish with the key publishes, with
// no round of cleanup in between. The move leaves the message confirmed,
// as the table of the queue keeps its key already.
func TestV02AckKeepsKey(t *testing.T) {
	db := openDB(t)
	makeV02(t, db)
	soon := v02Held(t, db, "jobs", "soon")
	later := v02Held(t, db, "jobs", "later")
	q := newQueue(t, db, "jobs")
	now := time.Now()
	until := now.Add(300 * time.Millisecond)
	if v02Do(t, db, v02AckKeep, ms(until), ms(now), soon, 1) != 1 || v02Do(t, db, v02AckKeep, ms(now.Add(v02Keep)), ms(now), later, 1) != 1 {
		t.Fatal("v0.2 could not confirm")
	}
	if m := marks(t, db, "jobs"); len(m) != 0 {
		t.Fatalf("the table of the queue holds keys %v for v0.2, want none: they are kept as v0.2 keeps them", m)
	}
	kept := map[string]int64{}
	for _, r := range rowsOf(t, db, defaultTable, "1") {
		if r.sub != "" || r.state != stateDone || len(r.body) != 0 {
			t.Fatalf("row %+v, want one kept for its key", r)
		}
		kept[r.key.String] = r.runAt
	}
	if len(kept) != 2 || kept["soon"] != ms(until) || kept["later"] != ms(now.Add(v02Keep)) {
		t.Fatalf("keys kept %v, want soon until %d, later until %d", kept, ms(until), ms(now.Add(v02Keep)))
	}
	for _, k := range []string{"soon", "later"} {
		publish(t, q, "of v0.3 "+k, Dedup(k))
	}
	time.Sleep(time.Until(until.Add(10 * time.Millisecond)))
	publish(t, q, "of v0.3 soon", Dedup("soon"))
	publish(t, q, "of v0.3 later", Dedup("later"))
	if published(t, db, "of v0.3 soon") != 1 || published(t, db, "of v0.3 later") != 0 {
		t.Fatalf("published soon %d and later %d times, want once and never", published(t, db, "of v0.3 soon"), published(t, db, "of v0.3 later"))
	}
	clean(t, q)
	if left := v02Left(t, db); len(left) != 0 {
		t.Fatalf("left in the table of v0.2: %v", left)
	}
	if rs := rowsOf(t, db, defaultTable, "dedup_key = 'later'"); len(rs) != 1 || rs[0].state != stateDone || rs[0].runAt != ms(now.Add(v02Keep)) {
		t.Fatalf("rows of later %+v, want the one kept for it", rs)
	}
	if v02PushKey(t, db, "jobs", "of v0.2", "later") {
		t.Error("v0.2 pushed a key kept")
	}
}

// The New of one queue puts the triggers on, and moves the messages of
// that queue only. A message with a key of another queue that waits, and
// that v0.2 takes after, is marked as it is taken: the New of that queue
// leaves it, held, and Publish with its key publishes nothing.
func TestV02TakesOtherQueue(t *testing.T) {
	db := openDB(t)
	makeV02(t, db)
	id := push(t, db, "jobs", "of v0.2", time.Now(), "k")
	newQueue(t, db, "other")
	claim(t, db, id, 9, time.Now().Add(time.Hour))
	q := newQueue(t, db, "jobs")
	if left := v02Left(t, db); fmt.Sprint(left) != fmt.Sprint([]int64{id}) {
		t.Fatalf("left in the table of v0.2: %v, want %d, held", left, id)
	}
	publish(t, q, "of v0.3", Dedup("k"))
	if n := published(t, db, "of v0.3"); n != 0 {
		t.Fatal("published the key of a message v0.2 holds")
	}
}

// A message with a key moves with it: then the table of the queue holds
// the key for v0.2 as a message, not as a key of v0.2.
func TestMigrateKeyed(t *testing.T) {
	db := openDB(t)
	makeV02(t, db)
	q := newQueue(t, db, "jobs")
	push(t, db, "jobs", "of v0.2", time.Now(), "k")
	if m := marks(t, db, "jobs"); fmt.Sprint(m) != "[k]" {
		t.Fatalf("the table of the queue holds keys %v for v0.2, want [k]", m)
	}
	clean(t, q)
	if left := v02Left(t, db); len(left) != 0 {
		t.Fatalf("left in the table of v0.2: %v", left)
	}
	if m := marks(t, db, "jobs"); len(m) != 0 {
		t.Fatalf("the table of the queue holds keys %v for v0.2, which has none", m)
	}
	if rs := rowsOf(t, db, defaultTable, "1"); len(rs) != 1 || string(rs[0].body) != "of v0.2" || rs[0].key.String != "k" || rs[0].state != stateWaiting {
		t.Fatalf("rows %+v, want the message moved with its key", rs)
	}
	if v02PushKey(t, db, "jobs", "of v0.2", "k") {
		t.Error("v0.2 pushed the key of the message moved")
	}
	publish(t, q, "of v0.3", Dedup("k"))
	if n := published(t, db, "of v0.3"); n != 0 {
		t.Error("published the key of the message moved")
	}
}

// A transaction that drops the table of v0.2, publishes, and is rolled
// back leaves the table of v0.2 as it was, with its triggers, and the keys
// held for it.
func TestPublishTxDropV02(t *testing.T) {
	db := openDB(t)
	makeV02(t, db)
	v02Held(t, db, "jobs", "held")
	q := newQueue(t, db, "jobs")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DROP TABLE ` + v02); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"held", "new"} {
		if err := q.PublishTx(t.Context(), tx, []byte("in tx"), Dedup(k)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if tr := triggers(t, db); !slices.Equal(tr, v02Triggers) {
		t.Fatalf("triggers %v, want %v", tr, v02Triggers)
	}
	if left := v02Left(t, db); len(left) != 1 {
		t.Fatalf("left in the table of v0.2: %v, want the one held", left)
	}
	publish(t, q, "of v0.3", Dedup("held"))
	publish(t, q, "of v0.3", Dedup("mine"))
	if n := published(t, db, "of v0.3"); n != 1 {
		t.Fatalf("published %d messages, want the one with a key v0.2 does not have", n)
	}
	if v02PushKey(t, db, "jobs", "of v0.2", "mine") || !v02PushKey(t, db, "jobs", "of v0.2", "new") {
		t.Error("v0.2 pushed a key the queue has, or not one it does not have")
	}
	if m := marks(t, db, "jobs"); fmt.Sprint(m) != "[held new]" {
		t.Errorf("the table of the queue holds keys %v for v0.2, want [held new]", m)
	}
}

// What the table of the queue holds for a key of v0.2 is no message: no
// Consume hands it out, live or dead, Stats counts it as nothing, Dead does
// not list it, Requeue and Delete do not find it, and cleanup leaves it.
// The first subscriptions declared do not get it, and Unsubscribe leaves
// it. It goes with the message of v0.2.
func TestMarkIsNoMessage(t *testing.T) {
	db := openDB(t)
	makeV02(t, db)
	id := v02Held(t, db, "jobs", "k")
	lim := limited(func(l *limits) {
		l.stale, l.deadFor, l.maxDead, l.keepKey = time.Millisecond, time.Millisecond, 1, time.Millisecond
	})
	q := newQueue(t, db, "jobs", lim)
	rs := rowsOf(t, db, defaultTable, "1")
	if len(rs) != 1 {
		t.Fatalf("rows %+v, want what is held for the key of v0.2", rs)
	}
	mark := rs[0]
	same := func(what string) {
		t.Helper()
		if rs := rowsOf(t, db, defaultTable, "1"); len(rs) != 1 || fmt.Sprint(rs[0]) != fmt.Sprint(mark) {
			t.Fatalf("%s: rows %+v, want %+v", what, rs, mark)
		}
	}
	zero := func(q *Queue, sub string) {
		t.Helper()
		st, err := q.Stats(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(st) != 1 || st[0] != (SubStats{Sub: sub}) {
			t.Fatalf("Stats %+v, want nothing in %q", st, sub)
		}
	}
	zero(q, "")
	for _, opts := range [][]ConsumeOption{nil, {Dead()}} {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		err := q.Consume(ctx, func(context.Context, *Message) error {
			t.Error("Consume handed out what is held for a key of v0.2")
			return nil
		}, opts...)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
	}
	same("Consume")
	if d, err := q.Dead(t.Context(), 10); err != nil || len(d) != 0 {
		t.Fatalf("Dead: %v, %v", d, err)
	}
	for name, f := range map[string]func(context.Context, ...int64) (int, error){"Requeue": q.Requeue, "Delete": q.Delete} {
		if n, err := f(t.Context(), mark.id); err != nil || n != 0 {
			t.Fatalf("%s: %d, %v", name, n, err)
		}
	}
	same("Requeue and Delete")
	clean(t, q)
	same("cleanup")
	sub := newQueue(t, db, "jobs", lim, Subscriptions("a"))
	same("the first subscription")
	zero(sub, "a")
	clean(t, sub)
	same("cleanup with a subscription")
	if err := sub.Unsubscribe(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	same("Unsubscribe")
	// Confirmed, and its key kept no more, v0.2 deletes it. What held the
	// key is kept no more either, and cleanup deletes it.
	now := time.Now()
	if v02Do(t, db, v02AckKeep, ms(now.Add(-time.Millisecond)), ms(now), id, 1) != 1 || v02Do(t, db, v02Purge, "jobs", ms(now)) != 1 {
		t.Fatal("v0.2 could not confirm and delete")
	}
	if m := marks(t, db, "jobs"); len(m) != 0 {
		t.Fatalf("the table of the queue holds keys %v for v0.2, which has none", m)
	}
	clean(t, q)
	if rs := rowsOf(t, db, defaultTable, "1"); len(rs) != 0 {
		t.Fatalf("rows %+v, want none", rs)
	}
}
