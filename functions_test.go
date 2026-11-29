// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/liustack/sqlite/internal/csqlite"
)

func fOpen(t *testing.T, dsn string, opts ...Option) *sql.DB {
	t.Helper()
	c, err := NewConnector(dsn, opts...)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(c)
	t.Cleanup(func() { db.Close() })
	return db
}

func fString(t *testing.T, db *sql.DB, q string, args ...any) string {
	t.Helper()
	var s string
	if err := db.QueryRow(q, args...).Scan(&s); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return s
}

func add1(args []driver.Value) (driver.Value, error) { return args[0].(int64) + 1, nil }

func TestWithFunction(t *testing.T) {
	when := time.Date(2026, 11, 4, 12, 30, 0, 0, time.UTC)
	db := fOpen(t, ":memory:",
		WithFunction("add1", 1, add1, Deterministic),
		WithFunction("stamp", 0, func([]driver.Value) (driver.Value, error) { return when, nil }),
		WithFunction("small", 0, func([]driver.Value) (driver.Value, error) { return int32(7), nil }),
		WithFunction("flag", 0, func([]driver.Value) (driver.Value, error) { return true, nil }),
		WithFunction("fail", 0, func([]driver.Value) (driver.Value, error) { return nil, errors.New("no luck") }),
		WithFunction("boom", 0, func([]driver.Value) (driver.Value, error) { panic("kaboom") }),
		WithFunction("odd", 0, func([]driver.Value) (driver.Value, error) { return struct{}{}, nil }),
	)
	db.SetMaxOpenConns(1)
	for q, want := range map[string]string{
		"SELECT add1(41)":          "42",
		"SELECT add1(add1(1))":     "3",
		"SELECT stamp()":           when.Format(timeFormat),
		"SELECT datetime(stamp())": "2026-11-04 12:30:00",
		"SELECT small()":           "7",
		"SELECT flag()":            "1",
	} {
		if got := fString(t, db, q); got != want {
			t.Errorf("%s = %q, want %q", q, got, want)
		}
	}
	for q, want := range map[string]string{
		"SELECT fail()": "no luck",
		"SELECT boom()": "kaboom",
		"SELECT odd()":  "struct {}",
	} {
		var s any
		err := db.QueryRow(q).Scan(&s)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v, want one with %q", q, err, want)
		}
	}
	// The one connection is still good after a panic.
	if got := fString(t, db, "SELECT add1(1)"); got != "2" {
		t.Fatal(got)
	}
}

func TestWithFunctionRefused(t *testing.T) {
	for name, opt := range map[string]Option{
		"no name":       WithFunction("", 0, add1),
		"long name":     WithFunction(strings.Repeat("f", 256), 0, add1),
		"nil function":  WithFunction("f", 0, nil),
		"nArg -2":       WithFunction("f", -2, add1),
		"nArg too many": WithFunction("f", 1001, add1),
		"unknown flag":  WithFunction("f", 0, add1, FuncFlag(1)),
	} {
		if _, err := NewConnector(":memory:", opt); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := NewConnector(":memory:", WithFunction("f", 1000, add1), WithFunction("g", -1, add1)); err != nil {
		t.Error(err)
	}
}

// resetRegistry undoes the Register calls of a test.
func resetRegistry(t *testing.T) {
	registry.Lock()
	opts, gen := registry.opts, registry.gen
	registry.Unlock()
	t.Cleanup(func() {
		registry.Lock()
		registry.opts, registry.gen = opts, gen
		registry.Unlock()
	})
}

func TestRegister(t *testing.T) {
	resetRegistry(t)
	before, err := NewConnector(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	Register(WithFunction("twice", 1, func(a []driver.Value) (driver.Value, error) { return a[0].(int64) * 2, nil }))
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := fString(t, db, "SELECT twice(21)"); got != "42" {
		t.Fatalf("twice(21) = %s", got)
	}
	// A connector made before Register does not have it.
	old := sql.OpenDB(before)
	defer old.Close()
	if err := old.QueryRow("SELECT twice(1)").Scan(new(int)); err == nil || !strings.Contains(err.Error(), "no such function") {
		t.Fatalf("a connector made before Register: %v", err)
	}
	// A bad option given to Register fails the connectors made after it.
	Register(WithFunction("", 0, add1))
	if _, err := sql.Open("sqlite", ":memory:"); err == nil {
		t.Fatal("sql.Open after a bad Register succeeded")
	}
}

// Group commit merges statements only between connections of one key, so
// connectors whose connections may have different functions never share
// one.
func TestFunctionsSeparateKeys(t *testing.T) {
	resetRegistry(t)
	dsn := "file:" + mPath(t)
	key := func(opts ...Option) string {
		t.Helper()
		c, err := NewConnector(dsn, opts...)
		if err != nil {
			t.Fatal(err)
		}
		return c.key
	}
	plain1, plain2 := key(), key()
	own1, own2 := key(WithFunction("f", 1, add1)), key(WithFunction("f", 1, add1))
	Register(WithFunction("g", 1, add1))
	reg1, reg2 := key(), key()
	regOwn := key(WithFunction("f", 1, add1))
	Register(WithFunction("h", 1, add1))
	reg3 := key()
	if plain1 != plain2 || reg1 != reg2 {
		t.Error("connectors of the same functions have different keys")
	}
	all := []string{plain1, own1, own2, reg1, regOwn, reg3}
	seen := map[string]int{}
	for i, k := range all {
		if j, ok := seen[k]; ok {
			t.Errorf("connectors %d and %d share a key %q", j, i, k)
		}
		seen[k] = i
	}
}

// A statement that calls a Go function marked Innocuous merges, and each
// caller gets the result of its own arguments, or its own error.
func TestMergeWithFunction(t *testing.T) {
	p := mPath(t)
	tag := WithFunction("tag", 1, func(a []driver.Value) (driver.Value, error) {
		n := a[0].(int64)
		if n == 2 {
			return nil, errors.New("not two")
		}
		if n == 3 {
			panic("not three")
		}
		return fmt.Sprintf("row-%d", n), nil
	}, Deterministic, Innocuous)
	db := fOpen(t, "file:"+p+asSQLite, tag)
	db.SetMaxOpenConns(8)
	mExec(t, db, `CREATE TABLE h(x); CREATE TABLE t(id INTEGER PRIMARY KEY, s TEXT)`)
	// The lock is held by another connector, whose connections merge
	// nothing of db's.
	other := mOpen(t, "file:"+p+asSQLite)
	sc, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var wl *writeLock
	sc.Raw(func(dc any) error { wl = dc.(*conn).wl; return nil })
	sc.Close()
	commits0, merged0 := wl.stats.commits.Load(), wl.stats.merged.Load()

	const n = 6
	type result struct {
		i   int
		id  int64
		err error
	}
	results := make(chan result, n)
	// The holder keeps the lock until every insert waits in the queue, so
	// they run as one batch.
	tx, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	mExec(t, tx, `INSERT INTO h VALUES (1)`)
	for i := range n {
		go func() {
			r, err := db.Exec(`INSERT INTO t(s) VALUES (tag(?))`, i)
			var id int64
			if err == nil {
				id, err = r.LastInsertId()
			}
			results <- result{i, id, err}
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for waiting() < n {
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d inserts wait", waiting(), n)
		}
		time.Sleep(time.Millisecond)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	ids := map[int]int64{}
	for range n {
		r := <-results
		switch r.i {
		case 2:
			if r.err == nil || !strings.Contains(r.err.Error(), "not two") {
				t.Errorf("tag(2): %v", r.err)
			}
		case 3:
			if r.err == nil || !strings.Contains(r.err.Error(), "not three") {
				t.Errorf("tag(3): %v", r.err)
			}
		default:
			if r.err != nil {
				t.Errorf("tag(%d): %v", r.i, r.err)
			}
			ids[r.i] = r.id
		}
	}
	// The two that failed are undone by their SAVEPOINTs, and the others
	// commit together.
	if c, m := wl.stats.commits.Load()-commits0, wl.stats.merged.Load()-merged0; c != 1 || m != n-2 {
		t.Errorf("%d batch commits of %d statements, want 1 of %d", c, m, n-2)
	}
	for i, id := range ids {
		if got := fString(t, db, `SELECT s FROM t WHERE id = ?`, id); got != fmt.Sprintf("row-%d", i) {
			t.Errorf("row %d of caller %d: %q", id, i, got)
		}
	}
	if c := mCount(t, db, `SELECT count(*) FROM t`); c != n-2 {
		t.Errorf("%d rows, want %d", c, n-2)
	}
}

// median collects numbers and gives their median.
type median struct{ xs []float64 }

func (m *median) Step(args []driver.Value) error {
	switch v := args[0].(type) {
	case int64:
		m.xs = append(m.xs, float64(v))
	case float64:
		m.xs = append(m.xs, v)
	case nil:
	default:
		return fmt.Errorf("median of a %T", v)
	}
	return nil
}

func (m *median) Final() (driver.Value, error) {
	if len(m.xs) == 0 {
		return nil, nil
	}
	slices.Sort(m.xs)
	n := len(m.xs)
	if n%2 == 1 {
		return m.xs[n/2], nil
	}
	return (m.xs[n/2-1] + m.xs[n/2]) / 2, nil
}

func TestWithAggregate(t *testing.T) {
	db := fOpen(t, ":memory:", WithAggregate("median", 1, func() Aggregate { return &median{} }, Deterministic))
	db.SetMaxOpenConns(1)
	mExec(t, db, `CREATE TABLE t(g, x); INSERT INTO t VALUES (1, 5), (1, 1), (1, 3), (2, 10), (2, 20), (3, NULL)`)
	got := fString(t, db, `SELECT group_concat(g || '=' || coalesce(m, 'null'), ' ') FROM (SELECT g, median(x) AS m FROM t GROUP BY g ORDER BY g)`)
	if got != "1=3.0 2=15.0 3=null" {
		t.Fatalf("medians: %s", got)
	}
	var s any
	if err := db.QueryRow(`SELECT median('x')`).Scan(&s); err == nil || !strings.Contains(err.Error(), "median of a string") {
		t.Fatalf("median('x'): %v", err)
	}
	// An aggregate in a write merges like any statement of its connector.
	mExec(t, db, `CREATE TABLE m(g, v); INSERT INTO m SELECT g, median(x) FROM t GROUP BY g`)
	if got := fString(t, db, `SELECT group_concat(v, ',') FROM m`); got != "3.0,15.0" {
		t.Fatalf("inserted medians: %s", got)
	}
}

func TestWithCollation(t *testing.T) {
	// Case and accents aside, then the bytes.
	fold := func(a, b string) int {
		if c := strings.Compare(strings.ToLower(a), strings.ToLower(b)); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	}
	db := fOpen(t, ":memory:", WithCollation("fold", fold))
	db.SetMaxOpenConns(1)
	mExec(t, db, `CREATE TABLE t(x TEXT COLLATE fold); CREATE INDEX tx ON t(x);
		INSERT INTO t VALUES ('b'), ('B'), ('a'), ('C')`)
	if got := fString(t, db, `SELECT group_concat(x, ',') FROM (SELECT x FROM t ORDER BY x)`); got != "a,B,b,C" {
		t.Fatalf("order: %s", got)
	}
	if got := fString(t, db, `SELECT count(*) FROM t WHERE x > 'b'`); got != "1" {
		t.Fatalf("x > 'b': %s rows", got)
	}
}

func TestOptionsRefused(t *testing.T) {
	newMedian := func() Aggregate { return &median{} }
	for name, opt := range map[string]Option{
		"aggregate without a name": WithAggregate("", 1, newMedian),
		"nil aggregate":            WithAggregate("m", 1, nil),
		"aggregate nArg -2":        WithAggregate("m", -2, newMedian),
		"nil window":               WithWindow("w", 1, nil),
		"window without a name":    WithWindow("", 1, func() Window { return &movingSum{} }),
		"collation without a name": WithCollation("", strings.Compare),
		"nil collation":            WithCollation("c", nil),
		"zero Option":              {},
	} {
		if _, err := NewConnector(":memory:", opt); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// intValuer is a driver.Valuer whose Value is a plain int, which a bound
// argument accepts.
type intValuer int

func (v intValuer) Value() (driver.Value, error) { return int(v), nil }

// panicError is an error whose Error method panics.
type panicError struct{}

func (panicError) Error() string { panic("no message") }

func TestFunctionResultsAndErrors(t *testing.T) {
	db := fOpen(t, ":memory:",
		WithFunction("valuer", 0, func([]driver.Value) (driver.Value, error) { return intValuer(7), nil }),
		WithFunction("badErr", 0, func([]driver.Value) (driver.Value, error) { return nil, panicError{} }))
	db.SetMaxOpenConns(1)
	if got := fString(t, db, `SELECT valuer()`); got != "7" {
		t.Fatalf("valuer() = %s", got)
	}
	var v any
	if err := db.QueryRow(`SELECT badErr()`).Scan(&v); err == nil || !strings.Contains(err.Error(), "no message") {
		t.Fatalf("badErr(): %v", err)
	}
	if got := fString(t, db, `SELECT valuer()`); got != "7" {
		t.Fatalf("after badErr(): %s", got)
	}
	for name, opt := range map[string]Option{
		"function":  WithFunction("f\x00g", 0, add1),
		"collation": WithCollation("c\x00d", strings.Compare),
	} {
		if _, err := NewConnector(":memory:", opt); err == nil {
			t.Errorf("a NUL in the name of a %s accepted", name)
		}
	}
}

// A collation that panics in one statement of a merged batch fails that
// statement and ends the transaction (SQLITE_NOMEM): the statements before
// it get SQLITE_ABORT_ROLLBACK, and those after it commit in the next batch.
func TestMergeWithCollationPanic(t *testing.T) {
	p := mPath(t)
	pc := WithCollation("pc", func(a, b string) int {
		if a == "zz" || b == "zz" {
			panic("cannot compare zz")
		}
		return strings.Compare(a, b)
	})
	db := fOpen(t, "file:"+p+asSQLite, pc)
	db.SetMaxOpenConns(8)
	mExec(t, db, `CREATE TABLE h(x); CREATE TABLE t(x TEXT); CREATE INDEX tx ON t(x COLLATE pc); INSERT INTO t VALUES ('m')`)
	other := mOpen(t, "file:"+p+asSQLite)
	sc, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var wl *writeLock
	sc.Raw(func(dc any) error { wl = dc.(*conn).wl; return nil })
	sc.Close()
	merged0 := wl.stats.merged.Load()

	words := []string{"a", "b", "zz", "c", "d"}
	errs := make(chan error, len(words))
	// The holder keeps the lock until every insert waits in the queue, in
	// the order of words, so they run as one batch in that order.
	tx, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	mExec(t, tx, `INSERT INTO h VALUES (1)`)
	deadline := time.Now().Add(5 * time.Second)
	for i, w := range words {
		go func() {
			_, err := db.Exec(`INSERT INTO t VALUES (?)`, w)
			var e *Error
			switch {
			case w == "zz":
				if !errors.Is(err, csqlite.ErrCollationPanic) || !strings.Contains(err.Error(), "cannot compare zz") {
					err = fmt.Errorf("zz: %v, want the panic", err)
				} else {
					err = nil
				}
			case i < slices.Index(words, "zz"):
				if !errors.As(err, &e) || e.ExtendedCode() != ABORT_ROLLBACK || !errors.Is(err, csqlite.ErrCollationPanic) {
					err = fmt.Errorf("%s: %v, want SQLITE_ABORT_ROLLBACK over the panic", w, err)
				} else {
					err = nil
				}
			}
			errs <- err
		}()
		for waiting() < i+1 {
			if time.Now().After(deadline) {
				t.Fatalf("%d of %d inserts wait", waiting(), i+1)
			}
			time.Sleep(time.Millisecond)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for range words {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if m := wl.stats.merged.Load() - merged0; m < 2 {
		t.Errorf("%d statements merged", m)
	}
	if got := fString(t, db, `SELECT group_concat(x, ',') FROM (SELECT x FROM t ORDER BY x)`); got != "c,d,m" {
		t.Fatalf("rows: %s", got)
	}
	if got := fString(t, db, `PRAGMA integrity_check`); got != "ok" {
		t.Fatalf("integrity_check: %s", got)
	}
}

// In a transaction of database/sql, a panic in a collation fails the
// statement, and SQLite rolls back the statement or the whole transaction.
// Once the transaction is gone, its next statements and its Commit fail:
// nothing runs on its own.
func TestCollationPanicInTx(t *testing.T) {
	pc := WithCollation("pc", func(a, b string) int {
		if a == "zz" || b == "zz" {
			panic("cannot compare zz")
		}
		return strings.Compare(a, b)
	})
	db := fOpen(t, "file:"+mPath(t)+asSQLite, pc)
	mExec(t, db, `CREATE TABLE t(x TEXT); CREATE INDEX tx ON t(x COLLATE pc); CREATE TABLE u(x TEXT); INSERT INTO u VALUES ('zz'), ('a')`)
	isPanic := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "cannot compare zz") {
			t.Fatalf("%s: %v, want the panic", what, err)
		}
	}
	for _, bad := range []string{
		`SELECT x FROM u ORDER BY x COLLATE pc`,
		`INSERT INTO t VALUES ('zz')`,
	} {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		mExec(t, tx, `INSERT INTO t VALUES ('before')`)
		_, err = tx.Exec(bad)
		isPanic(bad, err)
		_, after := tx.Exec(`INSERT INTO u VALUES ('after')`)
		commit := tx.Commit()
		if (after == nil) != (commit == nil) {
			t.Fatalf("%s: the insert after gave %v, Commit %v", bad, after, commit)
		}
		want := "0"
		if commit == nil {
			want = "1" // only the statement was rolled back
		}
		if got := fString(t, db, `SELECT count(*) FROM t WHERE x = 'before'`); got != want {
			t.Fatalf("%s: %s rows before, want %s", bad, got, want)
		}
		if got := fString(t, db, `SELECT count(*) FROM u WHERE x = 'after'`); got != want {
			t.Fatalf("%s: %s rows after, want %s", bad, got, want)
		}
		mExec(t, db, `DELETE FROM t WHERE x = 'before'; DELETE FROM u WHERE x = 'after'`)
	}
	mExec(t, db, `INSERT INTO t VALUES ('d')`)
	if got := fString(t, db, `PRAGMA integrity_check`); got != "ok" {
		t.Fatalf("integrity_check: %s", got)
	}
}

// Join hands several options over as one, and fails as the first bad one does.
func TestJoin(t *testing.T) {
	two := func([]driver.Value) (driver.Value, error) { return 2, nil }
	db := fOpen(t, ":memory:", Join(WithFunction("one", 0, func([]driver.Value) (driver.Value, error) { return 1, nil }), WithFunction("two", 0, two)))
	if got := fString(t, db, `SELECT one() + two()`); got != "3" {
		t.Fatalf("one() + two() = %s", got)
	}
	for name, opt := range map[string]Option{
		"a bad option inside": Join(WithFunction("ok", 0, two), WithFunction("", 0, two)),
		"a zero Option":       Join(Option{}),
	} {
		if _, err := NewConnector(":memory:", opt); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// movingSum is a sum a window frame moves over. It gives its result as an
// int, which comes back as an INTEGER.
type movingSum struct{ n int }

func (s *movingSum) Step(a []driver.Value) error    { s.n += int(a[0].(int64)); return nil }
func (s *movingSum) Inverse(a []driver.Value) error { s.n -= int(a[0].(int64)); return nil }
func (s *movingSum) Value() (driver.Value, error)   { return s.n, nil }
func (s *movingSum) Final() (driver.Value, error)   { return s.n, nil }

func withMovingSum() Option {
	return WithWindow("msum", 1, func() Window { return &movingSum{} }, Deterministic, Innocuous)
}

func TestWithWindow(t *testing.T) {
	db := fOpen(t, ":memory:", withMovingSum())
	db.SetMaxOpenConns(1)
	mExec(t, db, `CREATE TABLE t(x INTEGER); INSERT INTO t SELECT value FROM json_each('[1,2,3,4,5,6]')`)
	// The same as SQLite's own sum over the same frames.
	for _, frame := range []string{
		"ORDER BY x ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING",
		"ORDER BY x ROWS BETWEEN 2 PRECEDING AND 1 PRECEDING",
		"ORDER BY x RANGE BETWEEN 2 PRECEDING AND CURRENT ROW",
		"PARTITION BY x % 3 ORDER BY x GROUPS UNBOUNDED PRECEDING",
		"ORDER BY x ROWS BETWEEN CURRENT ROW AND UNBOUNDED FOLLOWING EXCLUDE CURRENT ROW",
	} {
		q := `SELECT group_concat(a || ':' || typeof(a) || ':' || coalesce(b, 0), ' ') FROM (SELECT msum(x) OVER w AS a, sum(x) OVER w AS b FROM t WINDOW w AS (` + frame + `) ORDER BY x)`
		got := fString(t, db, q)
		for _, p := range strings.Fields(got) {
			f := strings.Split(p, ":")
			if f[0] != f[2] || f[1] != "integer" {
				t.Errorf("%s: %s", frame, got)
				break
			}
		}
	}
	if got := fString(t, db, `SELECT msum(x) FROM t`); got != "21" {
		t.Errorf("msum as an aggregate = %s", got)
	}
}

// An INSERT that runs a window function marked Innocuous merges with others.
func TestMergeWithWindow(t *testing.T) {
	p := mPath(t)
	db := fOpen(t, "file:"+p+asSQLite, withMovingSum())
	db.SetMaxOpenConns(8)
	mExec(t, db, `CREATE TABLE h(x); CREATE TABLE src(x INTEGER); CREATE TABLE t(g, s);
		INSERT INTO src VALUES (1), (2), (3), (4)`)
	other := mOpen(t, "file:"+p+asSQLite)
	sc, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var wl *writeLock
	sc.Raw(func(dc any) error { wl = dc.(*conn).wl; return nil })
	sc.Close()
	commits0, merged0 := wl.stats.commits.Load(), wl.stats.merged.Load()
	const n = 6
	errs := make(chan error, n)
	tx, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	mExec(t, tx, `INSERT INTO h VALUES (1)`)
	for i := range n {
		go func() {
			_, err := db.Exec(`INSERT INTO t SELECT ?, msum(x) OVER (ORDER BY x ROWS 1 PRECEDING) FROM src`, i)
			errs <- err
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for waiting() < n {
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d inserts wait", waiting(), n)
		}
		time.Sleep(time.Millisecond)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for range n {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if c, m := wl.stats.commits.Load()-commits0, wl.stats.merged.Load()-merged0; c != 1 || m != n {
		t.Errorf("%d batch commits of %d statements, want 1 of %d", c, m, n)
	}
	if got := fString(t, db, `SELECT group_concat(s) FROM (SELECT s FROM t WHERE g = 3 ORDER BY rowid)`); got != "1,3,5,7" {
		t.Errorf("caller 3's rows: %s", got)
	}
	if got := mCount(t, db, `SELECT count(*) FROM t`); got != 4*n {
		t.Errorf("%d rows, want %d", got, 4*n)
	}
}
