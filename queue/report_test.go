// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/liustack/sqlite"
	"github.com/liustack/sqlite/internal/queuehook"
)

// reported is what sqlite.Stats says of the file path, nil when it does not
// list it.
func reported(t *testing.T, path string) *sqlite.FileStats {
	t.Helper()
	want, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range sqlite.Stats().Files {
		if fi, err := os.Stat(f.Path); err == nil && os.SameFile(fi, want) {
			return &f
		}
	}
	return nil
}

// A queue that New made is listed under its file by sqlite.Stats, sorted by
// table and then name, with no numbers until a round of cleanup counted
// them. A round counts the messages of each subscription.
func TestReportQueues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	db := openPath(t, path)
	jobs := newQueue(t, db, "jobs", Subscriptions("mail", "audit"))
	newQueue(t, db, "beta", Table("other"))
	newQueue(t, db, "alpha", Table("other"))
	newQueue(t, db, "jobs") // the same queue again

	f := reported(t, path)
	if f == nil {
		t.Fatal("sqlite.Stats does not list the file of the queues")
	}
	var names []string
	for _, q := range f.Queues {
		names = append(names, q.Table+"/"+q.Name)
		if !q.AsOf.IsZero() || len(q.Subs) != 0 {
			t.Errorf("%s/%s: %v %+v before any round of cleanup", q.Table, q.Name, q.AsOf, q.Subs)
		}
	}
	if got, want := fmt.Sprint(names), "[_liustack_queue/jobs other/alpha other/beta]"; got != want {
		t.Fatalf("queues %s, want %s", got, want)
	}

	publish(t, jobs, "a")
	publish(t, jobs, "b")
	before := time.Now()
	if err := jobs.round(t.Context(), "test"); err != nil {
		t.Fatal(err)
	}
	q := reported(t, path).Queues[0]
	if q.AsOf.Before(before) || q.AsOf.After(time.Now()) {
		t.Fatalf("counted at %v, want during the round, after %v", q.AsOf, before)
	}
	if len(q.Subs) != 2 || q.Subs[0].Sub != "audit" || q.Subs[1].Sub != "mail" ||
		q.Subs[0].Waiting != 2 || q.Subs[1].Waiting != 2 || q.Subs[0].Dead != 0 {
		t.Fatalf("%+v, want audit and mail with 2 messages waiting each", q.Subs)
	}
}

// A queue is listed while its database has a connection to the file. Once
// the database closes, the file opened again by another lists the queues of
// that one only, also while the program still holds the old queue.
func TestReportQueuesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	db := openPath(t, path)
	jobs := newQueue(t, db, "jobs")
	publish(t, jobs, "a")
	if err := jobs.round(t.Context(), "test"); err != nil {
		t.Fatal(err)
	}
	if f := reported(t, path); f == nil || len(f.Queues) != 1 || f.Queues[0].AsOf.IsZero() {
		t.Fatalf("sqlite.Stats of the file of a queue: %+v", f)
	}
	db.Close()

	again := openPath(t, path)
	if err := again.Ping(); err != nil {
		t.Fatal(err)
	}
	f := reported(t, path)
	if f == nil {
		t.Fatal("sqlite.Stats does not list the file opened again")
	}
	if len(f.Queues) != 0 {
		t.Fatalf("queues %+v of a database that closed", f.Queues)
	}
	newQueue(t, again, "jobs")
	if f := reported(t, path); len(f.Queues) != 1 || !f.Queues[0].AsOf.IsZero() {
		t.Fatalf("queues %+v, want the new one, not counted yet", f.Queues)
	}
	runtime.KeepAlive(jobs)
}

// A New that fails lists no queue: one that finds a table that is not a
// queue's, and one that would give a queue a subscription too many.
func TestReportFailedNew(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	db := openPath(t, path)
	if _, err := db.Exec(`CREATE TABLE other (x)`); err != nil {
		t.Fatal(err)
	}
	if _, err := New(t.Context(), db, "jobs", Table("other")); err == nil {
		t.Fatal("New on a table that is not a queue's: no error")
	}
	subs := make([]string, maxSubscriptions)
	for i := range subs {
		subs[i] = fmt.Sprint("s", i)
	}
	first := openPath(t, path)
	newQueue(t, first, "many", Subscriptions(subs...))
	first.Close()
	if _, err := New(t.Context(), db, "many", Subscriptions("one more")); err == nil {
		t.Fatalf("New with subscription %d: no error", maxSubscriptions+1)
	}
	if f := reported(t, path); f == nil || len(f.Queues) != 0 {
		t.Fatalf("sqlite.Stats after New failed: %+v", f)
	}
}

// consumesOf gives how the Consumes of q stand, as sqlite.Stats has them.
func consumesOf(q *Queue) []queuehook.ConsumeState {
	var out []queuehook.ConsumeState
	for _, c := range queuehook.Consumes() {
		if c.Path == q.reg.Path && c.Table == q.reg.Table && c.Queue == q.name {
			out = append(out, c)
		}
	}
	return out
}

// reportedConsume is the one Consume that sqlite.Stats lists of the file
// path, failing the test if it lists none or more.
func reportedConsume(t *testing.T, path string) sqlite.ConsumeStats {
	t.Helper()
	want, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	var found []sqlite.ConsumeStats
	for _, c := range sqlite.Stats().Consumes {
		if fi, err := os.Stat(c.Path); err == nil && os.SameFile(fi, want) {
			found = append(found, c)
		}
	}
	if len(found) != 1 {
		t.Fatalf("sqlite.Stats lists %+v of %s, want one Consume", found, path)
	}
	return found[0]
}
