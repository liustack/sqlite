// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"database/sql"
	"testing"
)

// loggedOf gives, for each message of queue, by ID, whether it is logged
// and its nonce.
func loggedOf(t *testing.T, db *sql.DB, queue string) map[int64][2]int64 {
	t.Helper()
	rs, err := db.Query(`SELECT id, logged, nonce FROM main.`+defaultTable+` WHERE queue = ?`, queue)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	out := map[int64][2]int64{}
	for rs.Next() {
		var id, logged, nonce int64
		if err := rs.Scan(&id, &logged, &nonce); err != nil {
			t.Fatal(err)
		}
		out[id] = [2]int64{logged, nonce}
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// A message is logged, kept in the index a reader by position reads and
// given a nonce, only when its queue keeps messages or has no default
// subscription: a plain queue pays for neither. Whoever writes the
// message, the trigger decides.
func TestLogged(t *testing.T) {
	db := openDB(t)
	plain := newQueue(t, db, "plain")
	sys := newQueue(t, db, "sys")
	kept := newQueue(t, db, "kept")
	for _, s := range []string{
		`UPDATE ` + defaultTable + `_queues SET no_default = 1 WHERE queue = 'sys'`,
		`UPDATE ` + defaultTable + `_queues SET retain = 60000 WHERE queue = 'kept'`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []*Queue{plain, sys, kept} {
		publish(t, q, "x")
		publish(t, q, "y", Dedup("k"))
		if _, err := db.Exec(`INSERT INTO `+defaultTable+` (queue, body, published_at, run_at) VALUES (?, x'00', 0, 0)`, q.name); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]int64{"plain": 0, "sys": 1, "kept": 1} {
		got := loggedOf(t, db, name)
		if len(got) != 3 {
			t.Fatalf("queue %s has %d messages, want 3", name, len(got))
		}
		nonces := map[int64]bool{}
		for id, m := range got {
			if m[0] != want {
				t.Errorf("message %d of queue %s: logged %d, want %d", id, name, m[0], want)
			}
			if want == 0 && m[1] != 0 {
				t.Errorf("message %d of plain queue %s has nonce %d", id, name, m[1])
			}
			nonces[m[1]] = true
		}
		if want == 1 && len(nonces) != 3 {
			t.Errorf("the messages of queue %s have nonces %v, want three of random()", name, got)
		}
	}
	if n := count(t, db, `SELECT count(*) FROM main.`+defaultTable+` INDEXED BY `+defaultTable+`_log WHERE logged AND queue IN ('plain', 'sys', 'kept')`); n != 6 {
		t.Fatalf("%s_log has %d messages, want the 6 logged", defaultTable, n)
	}
}
