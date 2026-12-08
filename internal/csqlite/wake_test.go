// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package csqlite

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// listedTables is a WakeTables a test changes.
type listedTables struct {
	mu   sync.Mutex
	list []string
}

func (l *listedTables) Any() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.list) > 0
}

func (l *listedTables) Has(table string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, t := range l.list {
		if strings.EqualFold(t, table) {
			return true
		}
	}
	return false
}

func (l *listedTables) add(table string) {
	l.mu.Lock()
	l.list = append(l.list, table)
	l.mu.Unlock()
	WakeTablesChanged()
}

// wakesOf prepares sql and says whether it wakes the queues, and whether it
// is mergeable.
func wakesOf(t *testing.T, c *Conn, sql string) (wakes, mergeable bool) {
	t.Helper()
	s, _, err := c.Prepare(sql)
	if err != nil {
		t.Fatal(sql, err)
	}
	defer s.Finalize()
	return s.Wakes(), s.Mergeable()
}

// A statement that inserts into a table of a queue wakes the queues, also
// from the body of a trigger, in any case of ASCII letters, and stays
// mergeable. Updates and deletes do not wake, nor does anything while no
// table is listed.
func TestWakes(t *testing.T) {
	c := open(t, filepath.Join(t.TempDir(), "w.db"))
	if err := c.Exec(`CREATE TABLE q(x); CREATE TABLE other(x); CREATE TABLE orders(x);
		CREATE TRIGGER orders_q AFTER INSERT ON orders BEGIN INSERT INTO Q VALUES (new.x); END;
		CREATE TRIGGER other_q AFTER UPDATE ON other BEGIN UPDATE q SET x = new.x; END`); err != nil {
		t.Fatal(err)
	}
	if w, _ := wakesOf(t, c, `INSERT INTO q VALUES (1)`); w {
		t.Fatal("an insert wakes with no tables of queues")
	}
	tables := &listedTables{}
	c.SetWakeTables(tables)
	if w, _ := wakesOf(t, c, `INSERT INTO q VALUES (1)`); w {
		t.Fatal("an insert wakes with no table listed")
	}
	tables.add("q")
	for sql, want := range map[string]bool{
		`INSERT INTO q VALUES (1)`:             true,
		`INSERT INTO main.Q SELECT 1`:          true,
		`INSERT INTO orders VALUES (1)`:        true,
		`UPDATE other SET x = 2`:               false,
		`UPDATE q SET x = 2`:                   false,
		`DELETE FROM q`:                        false,
		`INSERT INTO other VALUES (1)`:         false,
		`SELECT x FROM q`:                      false,
		`INSERT INTO q VALUES (1) RETURNING x`: true,
	} {
		w, m := wakesOf(t, c, sql)
		if w != want {
			t.Errorf("%s: wakes %v", sql, w)
		}
		if !m && !strings.HasPrefix(sql, "SELECT") {
			t.Errorf("%s: not mergeable", sql)
		}
	}
}

// A statement prepared before a table was listed wakes once it is sorted
// again or stepped, and one that SQLite prepares again inside its step, with a
// trigger that inserts into the table now, wakes from that step.
func TestWakesAfterChange(t *testing.T) {
	p := filepath.Join(t.TempDir(), "w.db")
	c := open(t, p)
	if err := c.Exec(`CREATE TABLE q(x); CREATE TABLE orders(x)`); err != nil {
		t.Fatal(err)
	}
	tables := &listedTables{}
	c.SetWakeTables(tables)
	s, _, err := c.Prepare(`INSERT INTO q VALUES (1)`)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Finalize()
	stepped, _, err := c.Prepare(`INSERT INTO q VALUES (2)`)
	if err != nil {
		t.Fatal(err)
	}
	defer stepped.Finalize()
	if s.Wakes() || stepped.Wakes() {
		t.Fatal("wakes before the table was listed")
	}
	tables.add("q")
	// Stepped with no Sort before, as in a transaction.
	if _, err := stepped.Step(); err != nil {
		t.Fatal(err)
	}
	if err := stepped.Reset(); err != nil {
		t.Fatal(err)
	}
	if !stepped.Wakes() {
		t.Fatal("does not wake once stepped after the table was listed")
	}
	if err := s.Sort(); err != nil {
		t.Fatal(err)
	}
	if !s.Wakes() {
		t.Fatal("does not wake once sorted after the table was listed")
	}

	o, _, err := c.Prepare(`INSERT INTO orders VALUES (1)`)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Finalize()
	if o.Wakes() {
		t.Fatal("an insert into orders wakes with no trigger")
	}
	other := open(t, p)
	if err := other.Exec(`CREATE TRIGGER orders_q AFTER INSERT ON orders BEGIN INSERT INTO q VALUES (new.x); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Step(); err != nil {
		t.Fatal(err)
	}
	if err := o.Reset(); err != nil {
		t.Fatal(err)
	}
	if o.Reprepares() == 0 {
		t.Fatal("SQLite did not prepare the insert again")
	}
	if !o.Wakes() {
		t.Fatal("the step that prepared the insert again with the trigger does not wake")
	}
	if v := mustOne(t, c, `SELECT count(*) FROM q`); v != "2" {
		t.Fatalf("q has %s rows", v)
	}
}
