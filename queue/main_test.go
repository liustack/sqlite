// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/liustack/sqlite"
	"github.com/liustack/sqlite/internal/queuehook"
)

// openDB opens a new database file. params are more parameters of the DSN,
// such as "_pragma=busy_timeout(200)".
//
// The file has no cleaners, as in a new process: on Linux a file made once
// another is deleted may get its inode, and the driver tells files apart by
// it, so the file would have the Signal, and the cleaners, of a test that
// ran before.
func openDB(t *testing.T, params ...string) *sql.DB {
	t.Helper()
	db := openPath(t, filepath.Join(t.TempDir(), "q.db"), params...)
	c, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var sig *queuehook.Signal
	if err := c.Raw(func(dc any) (err error) {
		sig, err = queuehook.Of(dc)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	cleaners.Range(func(k, _ any) bool {
		if k.(cleanerKey).sig == sig {
			cleaners.Delete(k)
		}
		return true
	})
	return db
}

func openPath(t *testing.T, path string, params ...string) *sql.DB {
	t.Helper()
	dsn := "file:" + filepath.ToSlash(path)
	if len(params) > 0 {
		dsn += "?" + strings.Join(params, "&")
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		waitRounds()
		db.Close()
	})
	return db
}

// waitRounds waits for the rounds of cleanup that run to end, so that none
// writes once the test closed its database and deletes its directory.
func waitRounds() {
	cleaners.Range(func(_, c any) bool {
		c.(*cleaner).wait()
		return true
	})
}

func newQueue(t *testing.T, db *sql.DB, name string, opts ...Option) *Queue {
	t.Helper()
	q, err := New(t.Context(), db, name, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func publish(t *testing.T, q *Queue, body string, opts ...PublishOption) {
	t.Helper()
	if err := q.Publish(t.Context(), []byte(body), opts...); err != nil {
		t.Fatal(err)
	}
}

// row is a row of the table of messages.
type row struct {
	id                 int64
	queue, sub         string
	state, attempt     int
	runAt, publishedAt int64
	body               []byte
	key, err           sql.NullString
}

// rowsOf gives the rows of the table where cond holds, by id.
func rowsOf(t *testing.T, db *sql.DB, table, cond string, args ...any) []row {
	t.Helper()
	rs, err := db.Query(`SELECT id, queue, sub, state, attempt, run_at, published_at, body, dedup_key, error FROM `+table+
		` WHERE `+cond+` ORDER BY id`, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out []row
	for rs.Next() {
		var r row
		if err := rs.Scan(&r.id, &r.queue, &r.sub, &r.state, &r.attempt, &r.runAt, &r.publishedAt, &r.body, &r.key, &r.err); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func count(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// subsOf gives the subscriptions of a queue as the table has them, by name.
func subsOf(t *testing.T, db *sql.DB, table, queue string) []string {
	t.Helper()
	rs, err := db.Query(`SELECT sub FROM `+table+`_subs WHERE queue = ? ORDER BY sub`, queue)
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

// ms is t in the milliseconds the table keeps.
func ms(t time.Time) int64 { return t.UnixMilli() }
