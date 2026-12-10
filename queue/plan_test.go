// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/liustack/sqlite"
	"github.com/liustack/sqlite/internal/csqlite"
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
	q := newQueue(t, db, "jobs")
	subscribe(t, q, "a", "b")
	args := []any{"jobs", 1, []byte("x"), 1}
	for name, s := range map[string]string{"publish": q.publish, "publish with a key": q.publishKey} {
		a := args
		if s == q.publishKey {
			a = append(a, "k", 1000)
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

// No statement of Consume reads a whole table either, also of ConsumeDead: each
// finds its rows by the index of the subscription, state and run_at, or by
// id. Those that look for the rows of one take read the rows of the
// subscription in that state: those held, or those dead after a take made
// some dead or gave some up.
func TestConsumePlans(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	for _, dead := range []bool{false, true} {
		noScans(t, q, consumeStmts(q, dead))
	}
}

// consumeStmts are the statements of a Consume or a ConsumeDead, and
// arguments for them.
func consumeStmts(q *Queue, dead bool) []stmt {
	s := q.consumeSQL(dead)
	// A dead message keeps why it died: the statements of a Consume with
	// Dead write no error.
	errs := func(args []any) []any {
		if dead {
			return args[:len(args)-1]
		}
		return args
	}
	held := []any{1, "", 3, 4, "error"}
	// The subscription and the generation of the queue (Consume.mine).
	mine := []any{1, 2}
	return []stmt{
		{"next", s.next, append([]any{"jobs", "a"}, mine...)},
		{"take", s.take, append(errs([]any{"jobs", "", 1, 2, 10, 20, "error"}), mine...)},
		{"takeAhead", s.takeAhead, append(errs([]any{"jobs", "", 1, 2, 10, 20, 1, 1000, "error"}), mine...)},
		{"fetch", s.fetch, []any{"jobs", "", 1}},
		{"release", s.release, []any{"jobs", "", 1}},
		{"taken", s.taken, []any{"jobs", "", 1}},
		{"giveBack", s.giveBack, []any{"[[1,2],[3,4]]", ""}},
		{"died", s.died, []any{"jobs", "", 1}},
		{"renew", s.renew, []any{1, "[[1,2],[3,4]]", ""}},
		{"done", s.done, held[:3]},
		{"retry", s.retry, errs(held)},
		{"again", s.again, held[:4]},
		{"dead", s.dead, errs([]any{1, "", 3, "error"})},
	}
}

// The statements of a Consume keep their program from one run to the next.
// SQLite compiles a statement again before each run when its plan was made
// for the value of an argument, as for LIMIT ?: a take would then cost two
// compiles, and the driver keeps no such statement.
func TestConsumeStatementsCompileOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	q := newQueue(t, openPath(t, path), "jobs")
	c, err := csqlite.Open(path, csqlite.OpenReadWrite|csqlite.OpenURI, "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.BusyTimeout(5000); err != nil {
		t.Fatal(err)
	}
	for _, dead := range []bool{false, true} {
		for _, st := range consumeStmts(q, dead) {
			s, _, err := c.Prepare(st.query)
			if err != nil {
				t.Fatalf("%s: %v", st.name, err)
			}
			// Numbers other than 0 and 1: SQLite may plan for a 0 or a 1 and
			// compile again when the value leaves them.
			for _, add := range []int64{10, 20} {
				for i, a := range st.args {
					switch v := a.(type) {
					case int:
						err = s.BindInt64(i+1, int64(v)+add)
					case string:
						err = s.BindText(i+1, v)
					default:
						t.Fatalf("%s: argument %d is a %T", st.name, i+1, a)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				for {
					row, err := s.Step()
					if err != nil {
						t.Fatalf("%s: %v", st.name, err)
					}
					if !row {
						break
					}
				}
				if err := s.Reset(); err != nil {
					t.Fatal(err)
				}
			}
			if s.PreparedAgain() {
				t.Errorf("%s (dead %v): SQLite compiled it again for other arguments", st.name, dead)
			}
			if err := s.Finalize(); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// The statements that hand the messages of the default subscription over
// to the named ones read a batch of them by the index of the queue, and
// look for one only there.
func TestHandOverPlans(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	s := q.handOverSQL()
	stmts := []stmt{
		{"left", s.left, []any{"jobs"}},
		{"copy", s.copy, []any{"jobs", 0, 10}},
		{"drop", s.drop, []any{"jobs", 0, 10}},
	}
	noScans(t, q, stmts)
	for _, c := range stmts {
		if p := strings.Join(plan(t, q, c.query, c.args...), "\n"); !strings.Contains(p, "INDEX "+defaultTable+"_due (queue=? AND sub=?") {
			t.Errorf("%s does not read the messages by %s_due:\n%s", c.name, defaultTable, p)
		}
	}
}

// The statements on dead messages read the dead ones of a subscription by
// their index, or find messages by ID.
func TestDeadPlans(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	s := q.deadSQL()
	noScans(t, q, []stmt{
		{"list", s.list, []any{"jobs", "", 0, 10}},
		{"requeue", s.requeue, []any{"jobs", "[1,2]", "", nil, 1}},
		{"remove", s.remove, []any{"jobs", "[1,2]", "", nil}},
	})
	if p := strings.Join(plan(t, q, s.list, "jobs", "", 0, 10), "\n"); !strings.Contains(p, defaultTable+"_dead") {
		t.Errorf("the list does not read %s_dead:\n%s", defaultTable, p)
	}
	byID(t, q, []stmt{
		{"requeue", s.requeue, []any{"jobs", "[1,2]", "", nil, 1}},
		{"remove", s.remove, []any{"jobs", "[1,2]", "", nil}},
	})
}

// byID fails the test unless each statement finds its rows by ID only, the
// ID of a message or the first column of the key of a delivery: a
// statement on a list of IDs that reads an index of the queue instead reads
// all the rows of the queue that index has. A read of the subscriptions of
// the queue by their key, to check that the subscription is there, is fine.
func byID(t *testing.T, q *Queue, stmts []stmt) {
	t.Helper()
	for _, c := range stmts {
		for _, step := range plan(t, q, c.query, c.args...) {
			if strings.HasPrefix(step, "SEARCH ") && !strings.Contains(step, "INTEGER PRIMARY KEY") && !strings.Contains(step, "USING PRIMARY KEY (msg=?") &&
				!strings.Contains(step, "_subs USING PRIMARY KEY") {
				t.Errorf("%s: %s", c.name, step)
			}
		}
	}
}

// Stats counts by the indexes of the table of messages, which it reads
// only.
func TestStatsPlans(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	noScans(t, q, []stmt{{"stats", q.statsSQL(), []any{"jobs"}}})
	for _, step := range plan(t, q, q.statsSQL(), "jobs") {
		if strings.HasPrefix(step, "SEARCH main."+deliveries+" ") && !strings.Contains(step, "COVERING INDEX") {
			t.Errorf("stats reads the table: %s", step)
		}
	}
}

// Cleanup finds its rows by the index of the subscription, state and
// run_at, or by that of the dead messages, and the subscriptions with rows
// by stepping through the index.
func TestCleanPlans(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	s := q.cleanSQL()
	noScans(t, q, []stmt{
		{"subs", s.subs, []any{"jobs"}},
		{"stale", s.stale, []any{"jobs", "", 0, 1, "why", 1, 10}},
		{"expired", s.expired, []any{"jobs", "", 1, 10}},
		{"over", s.over, []any{"jobs", "", 5, 10}},
		{"drop", s.drop, []any{"jobs", "gone", 10, 1}},
		{"left", s.left, []any{"jobs", "gone"}},
		{"keys", s.keys, []any{"jobs", 1, 10}},
	})
	// The keys no longer kept are found by when they were freed, not among
	// all the keys of the queue.
	if p := strings.Join(plan(t, q, s.keys, "jobs", 1, 10), "\n"); !strings.Contains(p, "INDEX "+defaultTable+"_freed (queue=? AND freed_at<?)") {
		t.Errorf("keys does not read %s_freed:\n%s", defaultTable, p)
	}
	for name, query := range map[string]string{"expired": s.expired, "over": s.over} {
		if p := strings.Join(plan(t, q, query, "jobs", "", 1, 10), "\n"); !strings.Contains(p, defaultTable+"_dead") {
			t.Errorf("%s does not read %s_dead:\n%s", name, defaultTable, p)
		}
	}
	// Over finds the newest it keeps, and then the oldest it drops, in the
	// order of the index. Sorted, or counted, each batch would read all the
	// dead messages of the subscription: a round that drops many would take
	// time that grows as their square.
	p := plan(t, q, s.over, "jobs", "", 5, 10)
	if j := strings.Join(p, "\n"); strings.Contains(j, "TEMP B-TREE") {
		t.Errorf("over sorts the dead messages:\n%s", j)
	}
	for _, step := range p {
		if strings.HasPrefix(step, "SEARCH main."+deliveries+" ") && !strings.Contains(step, "PRIMARY KEY") && !strings.Contains(step, "COVERING INDEX "+defaultTable+"_dead ") {
			t.Errorf("over reads the dead messages by more than their index: %s", step)
		}
	}
	if strings.Contains(s.over, "count(") {
		t.Error("over counts the dead messages")
	}
}

// The rule of noScans sees a statement that reads a whole table.
func TestNoScansSeesScans(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	if p := plan(t, q, `SELECT id FROM `+q.table+` WHERE body = x''`); len(p) != 1 || !strings.HasPrefix(p[0], "SCAN main.") {
		t.Fatalf("a scan of the table: %q", p)
	}
}

// stmt is a statement and arguments to plan it with.
type stmt struct {
	name  string
	query string
	args  []any
}

// noScans fails the test when a statement reads a whole table, or a whole
// index of one: the statements name the tables with their database, so
// such a step starts "SCAN main.". Steps that scan a constant row, the
// rows of a subquery, a JSON array or a common table expression are fine.
func noScans(t *testing.T, q *Queue, stmts []stmt) {
	t.Helper()
	for _, c := range stmts {
		p := plan(t, q, c.query, c.args...)
		t.Logf("%s:\n%s", c.name, strings.Join(p, "\n"))
		for _, step := range p {
			if strings.HasPrefix(step, "SCAN main.") {
				t.Errorf("%s: %s", c.name, step)
			}
		}
	}
}

// The triggers of the queue find their rows by key: a full scan in one
// would make each Publish, result or delete read a whole table. SQLite
// counts the steps of full scans of a statement and of the triggers it
// fires, which a trigger of the test that scans shows.
func TestTriggerScans(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	subscribe(t, q, "a", "b", "c")
	other := newQueue(t, db, "other")
	kept := newQueue(t, db, "kept")
	if _, err := db.Exec(`UPDATE ` + defaultTable + `_queues SET retain = 60000 WHERE queue = 'kept'`); err != nil {
		t.Fatal(err)
	}
	for i := range 200 {
		publish(t, q, fmt.Sprint(i), Dedup(fmt.Sprint("k", i)))
		publish(t, other, fmt.Sprint(i), Dedup(fmt.Sprint("k", i)))
		publish(t, kept, fmt.Sprint(i), Dedup(fmt.Sprint("k", i)))
	}
	for _, s := range []string{
		`CREATE TABLE probe (x)`,
		`CREATE TABLE scanned (y)`,
		`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 100) INSERT INTO scanned SELECT i FROM c`,
		`CREATE TRIGGER probe_scan AFTER INSERT ON probe BEGIN
			UPDATE probe SET x = (SELECT count(*) FROM scanned WHERE y = NEW.x) WHERE rowid = NEW.rowid;
		END`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	sqlite.TrackSQL(true)
	t.Cleanup(func() { sqlite.TrackSQL(false) })
	ids := column(t, db, `SELECT id FROM main.`+defaultTable+` WHERE queue = 'jobs' ORDER BY id LIMIT 3`)
	keptIDs := column(t, db, `SELECT id FROM main.`+defaultTable+` WHERE queue = 'kept' ORDER BY id LIMIT 2`)
	stmts := []string{
		// _fanout
		`INSERT INTO ` + defaultTable + ` (queue, run_at, body, published_at, dedup_key) VALUES ('jobs', 0, x'01', 0, 'triggers')`,
		// _fanout and _logged
		`INSERT INTO ` + defaultTable + ` (queue, run_at, body, published_at, dedup_key) VALUES ('kept', 0, x'01', 0, 'triggers')`,
		// _done keeps a logged message of a queue that keeps them
		`DELETE FROM ` + deliveries + ` WHERE msg = ` + keptIDs[0],
		// _gone notes the ID of a logged message deleted
		`DELETE FROM main.` + defaultTable + ` WHERE id = ` + keptIDs[1],
		// _done, with deliveries left
		`DELETE FROM ` + deliveries + ` WHERE msg = ` + ids[0] + ` AND sub = 'a'`,
		// _done for the last delivery, and _gone for its message
		`DELETE FROM ` + deliveries + ` WHERE msg = ` + ids[1],
		// _keyfreed, as _done marks the key of a message it keeps
		`UPDATE main.` + defaultTable + ` SET key_freed = 1 WHERE queue = 'jobs' AND dedup_key = 'triggers' AND key_freed = 0`,
		// _gone for a message with its deliveries
		`DELETE FROM main.` + defaultTable + ` WHERE id = ` + ids[2],
	}
	for _, s := range append(stmts, `INSERT INTO probe VALUES (50)`) {
		if res, err := db.Exec(s); err != nil {
			t.Fatal(err)
		} else if n, _ := res.RowsAffected(); n == 0 {
			t.Fatalf("%s changed nothing", s)
		}
	}
	scans := map[string]int64{}
	for _, st := range sqlite.SQLStats().Statements {
		scans[st.SQL] += st.FullScanSteps
	}
	if scans[`INSERT INTO probe VALUES (50)`] == 0 {
		t.Fatal("no full scan counted for the trigger that scans")
	}
	for _, s := range stmts {
		if n := scans[s]; n != 0 {
			t.Errorf("%d steps of full scans: %s", n, s)
		}
	}
	if n := count(t, db, `SELECT count(*) FROM `+deliveries+` WHERE msg IN (`+strings.Join(ids, ", ")+`)`); n != 2 {
		t.Fatalf("%d deliveries of the three messages left, want b's and c's of the first", n)
	}
}

// The cleanup of the messages a queue keeps reads the logged messages of
// the queue by _log, from where the last round ended or around a mark: a
// message of a queue that keeps messages is logged. The marks are read by
// time.
func TestTrimPlans(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs", Retain(time.Minute))
	s := q.trimSQL()
	stmts := []stmt{
		{"logged", s.logged, []any{"jobs", 1}},
		{"anchor", s.anchor, []any{"jobs", 10}},
		{"bound", s.bound, []any{"jobs", 1, 10, 5}},
		{"delete", s.delete, []any{"jobs", 1, 10}},
	}
	// sqlite_sequence has a row for each table with AUTOINCREMENT, and no
	// index: New reads it so too.
	for _, c := range []stmt{{"state", s.state, []any{"jobs", defaultTable}}, {"mark", s.mark, []any{defaultTable}}} {
		for _, step := range plan(t, q, c.query, c.args...) {
			if strings.HasPrefix(step, "SCAN main.") && step != "SCAN main.sqlite_sequence" {
				t.Errorf("%s: %s", c.name, step)
			}
		}
	}
	noScans(t, q, append(stmts,
		stmt{"prune", s.prune, nil},
		stmt{"horizon", s.horizon, []any{1000}},
		stmt{"now", s.now, []any{"jobs"}},
		stmt{"trim", s.trim, []any{"jobs", 5}},
	))
	for _, c := range stmts {
		p := strings.Join(plan(t, q, c.query, c.args...), "\n")
		if !strings.Contains(p, "INDEX "+defaultTable+"_log (queue=? AND id") {
			t.Errorf("%s does not read the messages by %s_log:\n%s", c.name, defaultTable, p)
		}
		if strings.Contains(p, "TEMP B-TREE") {
			t.Errorf("%s sorts:\n%s", c.name, p)
		}
	}
	for _, c := range []stmt{{"prune", s.prune, nil}, {"horizon", s.horizon, []any{1000}}} {
		if p := strings.Join(plan(t, q, c.query, c.args...), "\n"); !strings.Contains(p, "INTEGER PRIMARY KEY (rowid<?)") || strings.Contains(p, "TEMP B-TREE") {
			t.Errorf("%s does not read the marks by time:\n%s", c.name, p)
		}
	}
}
