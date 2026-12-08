// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package watcher

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// record is the row of a table watched in the table of records.
type record struct {
	table    string // as New was last given it
	cfg      config
	triggers []string
	since    time.Time
	expired  int64
}

// recordSQL makes the table of records: one row for each table watched,
// with what New was last given, the names of the triggers it made, when the
// table was first watched, and how many dead changes of it expired.
const recordSQL = `CREATE TABLE IF NOT EXISTS main.` + recordTable + ` (
	name       TEXT    NOT NULL PRIMARY KEY,
	tbl        TEXT    NOT NULL,
	options    TEXT    NOT NULL,
	triggers   TEXT    NOT NULL,
	created_at INTEGER NOT NULL,
	expired    INTEGER NOT NULL DEFAULT 0
) STRICT, WITHOUT ROWID`

// hasTable says whether the main database has the table name.
func hasTable(ctx context.Context, q querier, name string) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM main.sqlite_schema WHERE type = 'table' AND name = ?1`, name).Scan(&n)
	return n > 0, err
}

// readRecord reads the record of the table whose name in lower case is
// low, nil when it has none.
func readRecord(ctx context.Context, q querier, low string) (*record, error) {
	if ok, err := hasTable(ctx, q, recordTable); err != nil || !ok {
		return nil, err
	}
	var r record
	var opts, trigs string
	var since int64
	err := q.QueryRowContext(ctx, `SELECT tbl, options, triggers, created_at, expired FROM main.`+recordTable+` WHERE name = ?1`, low).
		Scan(&r.table, &opts, &trigs, &since, &r.expired)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := r.cfg.decode([]byte(opts)); err != nil {
		return nil, fmt.Errorf("watcher: the options of table %q in %s: %w", r.table, recordTable, err)
	}
	if err := json.Unmarshal([]byte(trigs), &r.triggers); err != nil {
		return nil, fmt.Errorf("watcher: the triggers of table %q in %s: %w", r.table, recordTable, err)
	}
	r.since = time.UnixMilli(since)
	return &r, nil
}

// readTriggers gives the triggers named for the table whose name in lower
// case is low, wherever they are, and the triggers of the package on the
// table name, those made for another name too.
func readTriggers(ctx context.Context, q querier, low, name string) ([]trigger, error) {
	names := triggerNames(low)
	rows, err := q.QueryContext(ctx, `SELECT name, tbl_name, sql FROM main.sqlite_schema WHERE type = 'trigger'
		AND (name IN (?1, ?2, ?3) OR substr(name, 1, ?4) = ?5 AND tbl_name = ?6 COLLATE NOCASE) ORDER BY name`,
		names[0], names[1], names[2], len(triggerPrefix), triggerPrefix, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []trigger
	for rows.Next() {
		var t trigger
		if err := rows.Scan(&t.name, &t.table, &t.sql); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// state is how a table and its watch stand in the database.
type state struct {
	rec   *record
	tbl   *table // nil when the table is not there
	trigs []trigger
}

// readState reads how the table name, whose name in lower case is low,
// stands. A table that is there and cannot be watched is an error.
func readState(ctx context.Context, q querier, low, name string) (*state, error) {
	var s state
	var err error
	if s.rec, err = readRecord(ctx, q, low); err != nil {
		return nil, err
	}
	if s.tbl, err = readTable(ctx, q, name); err != nil && !errors.Is(err, errNoTable) {
		return nil, err
	}
	if s.trigs, err = readTriggers(ctx, q, low, name); err != nil {
		return nil, err
	}
	return &s, nil
}

// elsewhere gives the tables other than the table, whose name in lower
// case is low, that triggers named for it are on: the table was renamed
// to one of them.
func (s *state) elsewhere(low string) []string {
	var out []string
	for _, t := range s.trigs {
		if slices.Contains(triggerNames(low), t.name) && lower(t.table) != low && !slices.Contains(out, t.table) {
			out = append(out, t.table)
		}
	}
	return out
}

// matches says whether the triggers of the table are want and no other,
// and the record says so.
func (s *state) matches(want map[string]trigger, cfg *config) bool {
	if s.rec == nil || !s.rec.cfg.equal(cfg) || !slices.Equal(s.rec.triggers, slices.Sorted(maps.Keys(want))) {
		return false
	}
	if len(s.trigs) != len(want) {
		return false
	}
	for _, t := range s.trigs {
		if w, ok := want[t.name]; !ok || w.sql != t.sql || w.table != t.table {
			return false
		}
	}
	return true
}

// missing gives the triggers that the record says the table has, and that
// it does not have: the table was dropped and made again, as by a
// migration, and the writes to it since were not seen.
func (s *state) missing(low string) []string {
	if s.rec == nil {
		return nil
	}
	var out []string
	for _, name := range s.rec.triggers {
		if !slices.ContainsFunc(s.trigs, func(t trigger) bool { return t.name == name && lower(t.table) == low }) {
			out = append(out, name)
		}
	}
	return out
}

// renamedError is the error of a table that is not there, whose triggers
// were found on others.
func renamedError(name string, to []string) error {
	return &tableError{fmt.Sprintf("watcher: table %q is not there, and its triggers were on table %s: it may have been renamed. They are dropped: New with the new name watches it, and Stop(%q) removes what is left of the old one",
		name, strings.Join(quoteAll(to), ", "), name)}
}

func quoteAll(s []string) []string {
	out := make([]string, len(s))
	for i, x := range s {
		out[i] = fmt.Sprintf("%q", x)
	}
	return out
}

// begin begins a transaction that holds the write lock of the file from its
// first statement, so that what it reads stays as it read it until it
// commits: with BEGIN IMMEDIATE, as the driver begins one unless the DSN
// names _txlock, and else with a first statement that writes. It makes the
// table of records when it is not there.
func begin(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, recordSQL); err != nil {
		tx.Rollback()
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM main.`+recordTable+` WHERE 0`); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// install makes the triggers of the table, whose name in lower case is low,
// those of cfg in tx, and checks that they compile and call only SQLite's
// own functions. It writes the record with them when rec is nil, and else
// keeps it as it is, as when Run makes the triggers of the record again.
// It drops the triggers of the package that are on the table and not
// wanted, and those named for it that are on another table. It says which
// triggers the record had and the table did not.
func install(ctx context.Context, tx *sql.Tx, low string, s *state, cfg *config, keep bool) (missing []string, err error) {
	want, err := wanted(low, s.tbl, cfg)
	if err != nil {
		return nil, err
	}
	names := slices.Sorted(maps.Keys(want))
	missing = s.missing(low)
	for _, t := range s.trigs {
		if w, ok := want[t.name]; ok && w.sql == t.sql && w.table == t.table {
			delete(want, t.name)
			continue
		}
		if _, err := tx.ExecContext(ctx, `DROP TRIGGER main.`+ident(t.name)); err != nil {
			return nil, err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if _, err := tx.ExecContext(ctx, want[name].sql); err != nil {
			return nil, fmt.Errorf("watcher: the trigger of table %q: %w", s.tbl.name, err)
		}
	}
	// What SQLite keeps is the statement as it was made: a When that ends
	// the trigger and starts another statement would make it otherwise.
	made, err := readTriggers(ctx, tx, low, s.tbl.name)
	if err != nil {
		return nil, err
	}
	for name, w := range want {
		if !slices.ContainsFunc(made, func(t trigger) bool { return t.name == name && t.sql == w.sql && t.table == w.table }) {
			return nil, fmt.Errorf("watcher: the trigger of table %q is not what New made: When must be one expression", s.tbl.name)
		}
	}
	if !keep {
		names, err := json.Marshal(names)
		if err != nil {
			return nil, err
		}
		opts, err := cfg.encode()
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO main.`+recordTable+` (name, tbl, options, triggers, created_at)
			VALUES (?1, ?2, ?3, ?4, `+nowMS+`)
			ON CONFLICT (name) DO UPDATE SET tbl = ?2, options = ?3, triggers = ?4`, low, s.tbl.name, string(opts), string(names)); err != nil {
			return nil, err
		}
	}
	if err := check(ctx, tx, s.tbl, cfg); err != nil {
		return nil, err
	}
	return missing, nil
}

// check prepares, in tx, a statement that compiles the trigger of each op
// of cfg on t, so that an error in When fails New, and checks that the
// triggers call no function but SQLite's own: another program that writes
// the table, which has no function of this one, would fail.
func check(ctx context.Context, tx *sql.Tx, t *table, cfg *config) error {
	own, err := builtins(ctx, tx)
	if err != nil {
		return err
	}
	for _, op := range cfg.Ops {
		p, err := probe(t, cfg, op)
		if err != nil {
			return err
		}
		calls, err := functions(ctx, tx, p)
		if err != nil {
			return fmt.Errorf("watcher: the trigger of %s on table %q does not compile (When?): %w", op, t.name, err)
		}
		for _, f := range calls {
			if !own[f] {
				return fmt.Errorf("watcher: the trigger of %s on table %q calls %s(), which is not a function of SQLite's own: another program that writes the table would fail without it", op, t.name, f)
			}
		}
	}
	return nil
}

// str gives a TEXT column as a string, "" for others.
func str(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case []byte:
		return string(v)
	}
	return ""
}

// builtins gives the names, in lower case, of SQLite's own functions that
// no function of the program replaced.
func builtins(ctx context.Context, q querier) (map[string]bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT name, max(builtin), min(builtin) FROM pragma_function_list GROUP BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		var most, least int
		if err := rows.Scan(&name, &most, &least); err != nil {
			return nil, err
		}
		if most == 1 && least == 1 {
			out[lower(name)] = true
		}
	}
	return out, rows.Err()
}

// functions gives the names, in lower case, of the functions a statement
// calls, its triggers included: EXPLAIN lists the programs of the triggers
// after the statement's own, and the opcodes that call a function name it
// in P4, as name(arguments).
func functions(ctx context.Context, q querier, stmt string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `EXPLAIN `+stmt)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	var out []string
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		switch str(vals[1]) {
		case "Function", "PureFunc", "AggStep", "AggStep1", "AggFinal", "AggValue", "AggInverse":
		default:
			continue
		}
		p4 := str(vals[5])
		if i := strings.IndexByte(p4, '('); i > 0 {
			name := lower(p4[:i])
			if !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	return out, rows.Err()
}
