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
	"math/rand/v2"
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
	missedAt time.Time // zero when no gap waits to be told
	// stopping is the ID of the last change Stop deletes, once it dropped
	// the triggers.
	stopping sql.NullInt64
	// gen is drawn at random as the record is made: a record of the table
	// made after a Stop has another.
	gen int64
}

// recordSQL makes the table of records: one row for each table watched,
// with what New was last given, the names of the triggers it made, when the
// table was first watched, how many dead changes of it expired, and when its
// triggers were found gone, until a Run told OnError. stopping is set
// once Stop dropped the triggers, to the ID of the last change it deletes,
// and the record goes once they are deleted. gen, made at random as the
// record is, tells a record from one made after a Stop.
const recordSQL = `CREATE TABLE IF NOT EXISTS main.` + recordTable + ` (
	name       TEXT    NOT NULL PRIMARY KEY,
	tbl        TEXT    NOT NULL,
	options    TEXT    NOT NULL,
	triggers   TEXT    NOT NULL,
	created_at INTEGER NOT NULL,
	expired    INTEGER NOT NULL DEFAULT 0,
	missed_at  INTEGER,
	stopping   INTEGER,
	gen        INTEGER NOT NULL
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
	var missed sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT tbl, options, triggers, created_at, expired, missed_at, stopping, gen FROM main.`+recordTable+` WHERE name = ?1`, low).
		Scan(&r.table, &opts, &trigs, &since, &r.expired, &missed, &r.stopping, &r.gen)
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
	if missed.Valid {
		r.missedAt = time.UnixMilli(missed.Int64)
	}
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

// loadState is readState in a read transaction of db, so that its queries
// see one state of the database: each on a connection of its own could
// find the table, and then no columns of it once a rename of another
// connection commits between them.
func loadState(ctx context.Context, db *sql.DB, low, name string) (*state, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return readState(ctx, tx, low, name)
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
	if s.rec == nil || s.rec.stopping.Valid || !s.rec.cfg.equal(cfg) || !slices.Equal(s.rec.triggers, slices.Sorted(maps.Keys(want))) {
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
// wanted, and those named for it that are on another table. When the
// record names triggers that the table does not have, it keeps when they
// were found gone (noteMissed).
func install(ctx context.Context, tx *sql.Tx, low string, s *state, cfg *config, keep bool) error {
	want, err := wanted(low, s.tbl, cfg)
	if err != nil {
		return err
	}
	names := slices.Sorted(maps.Keys(want))
	if len(s.missing(low)) > 0 {
		if err := noteMissed(ctx, tx, low); err != nil {
			return err
		}
	}
	for _, t := range s.trigs {
		if w, ok := want[t.name]; ok && w.sql == t.sql && w.table == t.table {
			delete(want, t.name)
			continue
		}
		if _, err := tx.ExecContext(ctx, `DROP TRIGGER main.`+ident(t.name)); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if _, err := tx.ExecContext(ctx, want[name].sql); err != nil {
			return fmt.Errorf("watcher: the trigger of table %q: %w", s.tbl.name, err)
		}
	}
	// What SQLite keeps is the statement as it was made: a When that ends
	// the trigger and starts another statement would make it otherwise.
	made, err := readTriggers(ctx, tx, low, s.tbl.name)
	if err != nil {
		return err
	}
	for name, w := range want {
		if !slices.ContainsFunc(made, func(t trigger) bool { return t.name == name && t.sql == w.sql && t.table == w.table }) {
			return fmt.Errorf("watcher: the trigger of table %q is not what New made: When must be one expression", s.tbl.name)
		}
	}
	if !keep {
		names, err := json.Marshal(names)
		if err != nil {
			return err
		}
		opts, err := cfg.encode()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO main.`+recordTable+` (name, tbl, options, triggers, created_at, gen)
			VALUES (?1, ?2, ?3, ?4, `+nowMS+`, ?5)
			ON CONFLICT (name) DO UPDATE SET tbl = ?2, options = ?3, triggers = ?4`, low, s.tbl.name, string(opts), string(names), rand.Int64()); err != nil {
			return err
		}
	}
	return check(ctx, tx, low, s.tbl, cfg)
}

// noteMissed keeps in the record of the table, whose name in lower case is
// low, that its triggers were found gone now, unless a gap not yet told is
// kept already: a Run with OnError tells it, and clears it.
func noteMissed(ctx context.Context, ex interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}, low string) error {
	_, err := ex.ExecContext(ctx, `UPDATE main.`+recordTable+` SET missed_at = coalesce(missed_at, `+nowMS+`) WHERE name = ?1 AND stopping IS NULL`, low)
	return err
}

// check makes SQLite compile, in tx, the trigger of each op of cfg on t,
// whose name in lower case is low, with a statement that writes nothing:
// an error in When fails New. And it checks that the When adds nothing
// that another program writing the table would lack: a function, a
// collation or a module of virtual tables of this program. What the table
// needs of them itself, as a generated column or a trigger of the program
// that calls a function of it, it needs without the When too: so the
// check compares the statement with the trigger made without the When, and
// leaves the trigger as cfg has it.
func check(ctx context.Context, tx *sql.Tx, low string, t *table, cfg *config) error {
	bare := *cfg
	bare.When = ""
	for _, op := range cfg.Ops {
		p, err := probe(t, cfg, op)
		if err != nil {
			return err
		}
		if cfg.When == "" {
			if _, err := depsOf(ctx, tx, p); err != nil {
				return fmt.Errorf("watcher: the trigger of %s on table %q does not compile: %w", op, t.name, err)
			}
			continue
		}
		without, err := swap(ctx, tx, low, t, &bare, op, p)
		if err != nil {
			return fmt.Errorf("watcher: the trigger of %s on table %q does not compile: %w", op, t.name, err)
		}
		with, err := swap(ctx, tx, low, t, cfg, op, p)
		if err != nil {
			return fmt.Errorf("watcher: the trigger of %s on table %q does not compile (When?): %w", op, t.name, err)
		}
		if err := added(ctx, tx, with, without, fmt.Sprintf("the When of the trigger of %s on table %q", op, t.name)); err != nil {
			return err
		}
	}
	return nil
}

// swap makes the trigger of op on t that cfg says, in place of the one
// there, and gives what the probe p needs then.
func swap(ctx context.Context, tx *sql.Tx, low string, t *table, cfg *config, op Op, p string) (deps, error) {
	s, err := triggerSQL(low, t, cfg, op)
	if err != nil {
		return deps{}, err
	}
	if _, err := tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS main."+ident(triggerName(low, op))); err != nil {
		return deps{}, err
	}
	if _, err := tx.ExecContext(ctx, s); err != nil {
		return deps{}, err
	}
	return depsOf(ctx, tx, p)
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
