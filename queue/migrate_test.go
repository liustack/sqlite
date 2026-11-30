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
	v02ClaimN  = `UPDATE ` + v02 + ` SET state = 1, attempt = 1, token = ?1, run_at = ?2 WHERE id IN (
		SELECT m.id FROM ` + v02 + ` AS m WHERE m.queue = ?3 AND m.state = 0 AND m.attempt = 0 AND m.run_at <= ?4 ORDER BY m.run_at, m.id LIMIT ?5)`
)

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
// indexes, as the database has them.
func v02Schemas(t *testing.T, db *sql.DB) string {
	t.Helper()
	rs, err := db.Query(`SELECT sql FROM main.sqlite_schema WHERE tbl_name = 'liustack_queue' ORDER BY name`)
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

// isMark says that a row of the table of v0.2 is one the move left to hold
// a key there: confirmed, and kept for its key until the largest time.
const isMark = `state = 2 AND run_at = 9223372036854775807`

// v02Left gives the IDs of the rows of the table of v0.2 but those that
// hold a key for the move.
func v02Left(t *testing.T, db *sql.DB) []int64 {
	t.Helper()
	return column[int64](t, db, `SELECT id FROM `+v02+` WHERE NOT (`+isMark+`) ORDER BY id`)
}

// marks gives the keys of the rows that hold a key for the move.
func marks(t *testing.T, db *sql.DB) []string {
	t.Helper()
	return column[string](t, db, `SELECT dedup_key FROM `+v02+` WHERE `+isMark+` ORDER BY dedup_key`)
}

// column gives the first column of the rows of a query.
func column[T any](t *testing.T, db *sql.DB, query string, args ...any) []T {
	t.Helper()
	rs, err := db.Query(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out []T
	for rs.Next() {
		var v T
		if err := rs.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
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
	// The keys moved are held there, and not k2, which v0.2 no longer kept.
	if m := marks(t, db); fmt.Sprint(m) != "[k1 k3 k4]" {
		t.Fatalf("keys held in the table of v0.2: %v, want k1, k3 and k4", m)
	}
	if s := v02Schemas(t, db); s != schema {
		t.Fatalf("the table of v0.2 changed:\n%s\nwas\n%s", s, schema)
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
// message.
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
					now := time.Now()
					res, err = db.Exec(v02AckKeep, ms(now.Add(v02Keep)), ms(now), id, token)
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
	for _, r := range rowsOf(t, db, defaultTable, "state <> 2") {
		handled = append(handled, string(r.body))
	}
	// Each key is held in the table of v0.2, once: by the message moved, or
	// by the one v0.2 confirmed, which moved too.
	var keys []string
	for i := 0; i < n; i += 3 {
		keys = append(keys, fmt.Sprint("k", i))
	}
	slices.Sort(keys)
	if m := marks(t, db); !slices.Equal(m, keys) {
		t.Errorf("%d keys held in the table of v0.2, want each of the %d once", len(m), len(keys))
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
	if m := marks(t, db); fmt.Sprint(m) != "[k]" {
		t.Fatalf("keys held in the table of v0.2: %v, want k", m)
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
	if m := marks(t, db); fmt.Sprint(m) != "[k]" {
		t.Fatalf("keys held in the table of v0.2: %v, want k", m)
	}
}

// A message with a key leaves a row in the table of v0.2 as it moves, or as
// it is dropped because the queue has its key: a row that holds the key
// there, so that v0.2 does not let in a message with it while the queue has
// it. No statement of v0.2 takes it, gives it back, confirms it or deletes
// it. Once the queue no longer has the key, a round of cleanup deletes the
// row, and v0.2 may publish the key again.
func TestMigrateMarks(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs", limited(func(l *limits) { l.keepKey = time.Millisecond }))
	publish(t, q, "of v0.3", Dedup("k2"))
	makeV02(t, db)
	now := time.Now()
	push(t, db, "jobs", "of v0.2", now, "k1")
	push(t, db, "jobs", "dropped", now, "k2")
	push(t, db, "jobs", "no key", now, "")
	clean(t, q)
	if left := v02Left(t, db); len(left) != 0 {
		t.Fatalf("left in the table of v0.2: %v", left)
	}
	if m := marks(t, db); fmt.Sprint(m) != "[k1 k2]" {
		t.Fatalf("keys held in the table of v0.2: %v, want k1 and k2", m)
	}
	// Whatever time the clock of v0.2 reads.
	later := ms(now.Add(100 * 365 * 24 * time.Hour))
	for _, k := range []string{"k1", "k2"} {
		if v02Do(t, db, v02Push, "jobs", []byte("again"), later, k, later) != 0 {
			t.Errorf("v0.2 published %s while the queue has it", k)
		}
	}
	if err := db.QueryRow(v02Probe, "jobs", later, 10).Scan(new(int64), new(int), new(int), new(int64)); err != sql.ErrNoRows {
		t.Errorf("v0.2 found a message to take: %v", err)
	}
	if v02Do(t, db, v02ClaimN, 1, later, "jobs", later, 10) != 0 {
		t.Error("PopN of v0.2 took a row")
	}
	if v02Do(t, db, v02Purge, "jobs", later) != 0 {
		t.Error("v0.2 deleted a row that holds a key")
	}
	clean(t, q)
	if m := marks(t, db); fmt.Sprint(m) != "[k1 k2]" {
		t.Fatalf("keys held in the table of v0.2: %v, want k1 and k2 while the queue has them", m)
	}

	// Handled, the messages keep their keys for a millisecond.
	handled := make(chan string, 2)
	r := consume(t, q, func(_ context.Context, m *Message) error {
		handled <- string(m.Body)
		return nil
	})
	recv(t, handled, "a message")
	recv(t, handled, "a message")
	eventually(t, 5*time.Second, "the messages are handled", func() bool {
		return count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE state <> 2`) == 0
	})
	if err := r.stop(t, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	clean(t, q)
	if m := marks(t, db); len(m) != 0 {
		t.Fatalf("keys held in the table of v0.2: %v, want none once the queue let them go", m)
	}
	if v02Do(t, db, v02Push, "jobs", []byte("again"), ms(now), "k1", ms(now)) != 1 {
		t.Error("v0.2 could not publish k1 once the queue let it go")
	}
}

// A round deletes the rows that hold keys the queue let go a batch at a
// time, up to all of them.
func TestMigrateMarksBatches(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs", limited(func(l *limits) { l.batch = 2 }))
	makeV02(t, db)
	for i := range 5 {
		push(t, db, "jobs", "x", time.Now(), fmt.Sprint("k", i))
	}
	clean(t, q)
	if m := marks(t, db); len(m) != 5 {
		t.Fatalf("keys held in the table of v0.2: %v, want 5", m)
	}
	if _, err := db.Exec(`UPDATE ` + defaultTable + ` SET state = 2, run_at = 0`); err != nil {
		t.Fatal(err)
	}
	clean(t, q)
	if m := marks(t, db); len(m) != 0 {
		t.Fatalf("keys held in the table of v0.2: %v, want none", m)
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
	if s := v02Schemas(t, db); s != schema {
		t.Fatalf("the table of v0.2 changed:\n%s\nwas\n%s", s, schema)
	}
	if left := v02Left(t, db); len(left) != 1 {
		t.Fatalf("left in the table of v0.2: %v", left)
	}
}

// A Publish with a key of a queue on the default table, while the table of
// v0.2 is there, looks in it too: a message of v0.2 with the key that
// waits, is held, is dead, or was confirmed and keeps its key, keeps the
// message out, as one of the queue would. A mark does not: whether the
// queue has the key says.
func TestPublishKeyOfV02(t *testing.T) {
	for _, inTx := range []bool{false, true} {
		t.Run(fmt.Sprint("tx=", inTx), func(t *testing.T) {
			db := openDB(t)
			makeV02(t, db)
			q := newQueue(t, db, "jobs")
			now := time.Now()
			// A mark of a key the queue let go.
			push(t, db, "jobs", "moved", now, "mark")
			clean(t, q)
			if _, err := db.Exec(`UPDATE ` + defaultTable + ` SET state = 2, run_at = 0`); err != nil {
				t.Fatal(err)
			}
			if m := marks(t, db); fmt.Sprint(m) != "[mark]" {
				t.Fatalf("keys held in the table of v0.2: %v, want mark", m)
			}
			push(t, db, "jobs", "waiting", now, "waiting")
			held := push(t, db, "jobs", "held", now, "held")
			claim(t, db, held, 1, now.Add(time.Hour))
			kept := push(t, db, "jobs", "kept", now, "kept")
			claim(t, db, kept, 2, now.Add(time.Hour))
			v02Do(t, db, v02AckKeep, ms(now.Add(v02Keep)), ms(now), kept, 2)
			gone := push(t, db, "jobs", "gone", now, "gone")
			claim(t, db, gone, 3, now.Add(time.Hour))
			v02Do(t, db, v02AckKeep, ms(now.Add(-time.Second)), ms(now.Add(-v02Keep)), gone, 3)
			dead := push(t, db, "jobs", "dead", now, "dead")
			claim(t, db, dead, 4, now.Add(time.Hour))
			v02Do(t, db, v02Fail, "bad", ms(now), dead, 4)
			push(t, db, "other", "of another queue", now, "other")
			for key, in := range map[string]bool{"waiting": false, "held": false, "kept": false, "dead": false, "gone": true, "mark": true, "other": true, "new": true} {
				body := []byte("of v0.3 " + key)
				if inTx {
					tx, err := db.Begin()
					if err != nil {
						t.Fatal(err)
					}
					if err := q.PublishTx(t.Context(), tx, body, Dedup(key)); err != nil {
						t.Fatal(err)
					}
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
				} else if err := q.Publish(t.Context(), body, Dedup(key)); err != nil {
					t.Fatal(err)
				}
				if n := count(t, db, `SELECT count(*) FROM `+defaultTable+` WHERE body = ?`, body); (n == 1) != in {
					t.Errorf("key %s: published %d, want %v", key, n, in)
				}
			}
		})
	}
}

// Once the table of v0.2 is dropped, a Publish with a key of a process that
// looked in it looks no more: the statement runs again without it, also in
// the transaction of PublishTx, which the statement that failed left as it
// was.
func TestPublishKeyV02Dropped(t *testing.T) {
	db := openDB(t)
	makeV02(t, db)
	if _, err := db.Exec(`CREATE TABLE app (x)`); err != nil {
		t.Fatal(err)
	}
	q := newQueue(t, db, "jobs")
	other := newQueue(t, db, "jobs")
	if _, err := db.Exec(`DROP TABLE main.liustack_queue`); err != nil {
		t.Fatal(err)
	}
	if err := other.Publish(t.Context(), []byte("outside"), Dedup("a")); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, s := range []string{`INSERT INTO app VALUES (1)`, ``, `INSERT INTO app VALUES (2)`} {
		if s == "" {
			err = q.PublishTx(t.Context(), tx, []byte("in a transaction"), Dedup("b"))
		} else {
			_, err = tx.Exec(s)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if q.lookV02.Load() {
		t.Error("Publish still looks in the table of v0.2")
	}
	if n := count(t, db, `SELECT count(*) FROM app`); n != 2 {
		t.Errorf("the transaction wrote %d rows of its own, want 2", n)
	}
	if rs := rowsOf(t, db, defaultTable, "1"); len(rs) != 2 || string(rs[0].body) != "outside" || string(rs[1].body) != "in a transaction" {
		t.Fatalf("rows %+v, want the two messages", rs)
	}
	if err := q.Publish(t.Context(), []byte("outside"), Dedup("a")); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT count(*) FROM `+defaultTable); n != 2 {
		t.Errorf("%d rows, want the key a kept", n)
	}
}
