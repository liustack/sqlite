// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"strings"
	"testing"
)

// plan is the query plan of a statement, a line for each step.
func plan(t *testing.T, q *Queue, query string, args ...any) []string {
	t.Helper()
	rs, err := q.db.Query(`EXPLAIN QUERY PLAN `+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out []string
	for rs.Next() {
		var id, parent, unused int
		var detail string
		if err := rs.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, detail)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// No statement of Publish reads a whole table: with a backlog, or many
// queues, it would slow every Publish down. The key is looked up in its
// index.
func TestPublishPlans(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs", Subscriptions("a", "b"))
	args := []any{"jobs", 1, []byte("x"), 1}
	for name, s := range map[string]string{"publish": q.publish, "publish with a key": q.publishKey} {
		a := args
		if s == q.publishKey {
			a = append(a, "k")
		}
		p := plan(t, q, s, a...)
		t.Logf("%s:\n%s", name, strings.Join(p, "\n"))
		for _, step := range p {
			if strings.HasPrefix(step, "SCAN ") && !strings.HasPrefix(step, "SCAN CONSTANT ROW") && !strings.HasPrefix(step, "SCAN (subquery") {
				t.Errorf("%s: %s", name, step)
			}
		}
		if name == "publish with a key" && !strings.Contains(strings.Join(p, "\n"), defaultTable+"_key") {
			t.Errorf("%s does not look the key up in %s_key", name, defaultTable)
		}
	}
}
