// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package watcher

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// deps is what a statement needs of the connection that runs it, as EXPLAIN
// shows it: its programs and those of the triggers it fires.
type deps struct {
	// funcs are the functions it calls, as name/arguments in lower case.
	funcs map[string]bool
	// colls are the collations it compares with, in lower case.
	colls map[string]bool
	// vtabs are the virtual tables it reads, as EXPLAIN names them: by
	// where the table of the connection is in memory (vtab:<address>).
	vtabs map[string]bool
}

// The opcodes that name what a statement needs in P4.
var (
	// funcOps call a function: P4 is name(arguments).
	funcOps = []string{"Function", "PureFunc", "AggStep", "AggStep1", "AggFinal", "AggValue", "AggInverse"}
	// collOps compare with a collation: P4 is name-encoding.
	collOps = []string{"Eq", "Ne", "Lt", "Le", "Gt", "Ge", "CollSeq"}
)

// keyInfo is P4 of an opcode with a key: k(fields,collation,...), each
// collation with - for a descending field and N. for one with nulls last
// before it, and B for BINARY.
var keyInfo = regexp.MustCompile(`^k\(\d+((,[^,]*)*)\)$`)

// depsOf gives what stmt needs.
func depsOf(ctx context.Context, q querier, stmt string) (deps, error) {
	d := deps{funcs: map[string]bool{}, colls: map[string]bool{}, vtabs: map[string]bool{}}
	rows, err := q.QueryContext(ctx, `EXPLAIN `+stmt)
	if err != nil {
		return d, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return d, err
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return d, err
		}
		op, p4 := str(vals[1]), str(vals[5])
		switch {
		case slices.Contains(funcOps, op):
			if i := strings.IndexByte(p4, '('); i > 0 && strings.HasSuffix(p4, ")") {
				d.funcs[lower(p4[:i])+"/"+p4[i+1:len(p4)-1]] = true
			}
		case slices.Contains(collOps, op):
			if i := strings.LastIndexByte(p4, '-'); i > 0 {
				d.colls[lower(p4[:i])] = true
			}
		case op == "VOpen":
			d.vtabs[p4] = true
		}
		if m := keyInfo.FindStringSubmatch(p4); m != nil {
			for c := range strings.SplitSeq(strings.TrimPrefix(m[1], ","), ",") {
				c = strings.TrimPrefix(strings.TrimPrefix(c, "-"), "N.")
				if c == "B" || c == "" {
					c = "binary"
				}
				d.colls[lower(c)] = true
			}
		}
	}
	return d, rows.Err()
}

// sqliteCollations are SQLite's own collations.
var sqliteCollations = []string{"binary", "nocase", "rtrim"}

// sqliteModules are SQLite's own modules of virtual tables in the build of
// the driver, but for those of PRAGMAs (pragma_*), which SQLite makes as
// they are used. TestSQLiteModules holds the list to the build.
var sqliteModules = []string{"fts5", "fts5vocab", "json_each", "json_tree", "rtree", "rtree_i32"}

// added checks that with needs nothing of the program that without does
// not: a function, a collation or a module of virtual tables that another
// program writing the table would not have, as the sqlite3 shell has none
// of this program's. what names the statement for the error.
func added(ctx context.Context, q querier, with, without deps, what string) error {
	for _, f := range slices.Sorted(maps.Keys(with.funcs)) {
		if without.funcs[f] {
			continue
		}
		name, n, _ := strings.Cut(f, "/")
		args, err := strconv.Atoi(n)
		if err != nil {
			return fmt.Errorf("watcher: %s calls %s(%s): %w", what, name, n, err)
		}
		var own int
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM pragma_function_list WHERE builtin = 1 AND name = ?1 COLLATE NOCASE AND narg IN (?2, -1)`, name, args).Scan(&own); err != nil {
			return err
		}
		if own == 0 {
			return fmt.Errorf("watcher: %s calls %s() with %d arguments, a function of this program: another program that writes the table would not have it, and its writes would fail", what, name, args)
		}
	}
	for _, c := range slices.Sorted(maps.Keys(with.colls)) {
		if !without.colls[c] && !slices.Contains(sqliteCollations, c) {
			return fmt.Errorf("watcher: %s compares with collation %s, a collation of this program: another program that writes the table would not have it, and its writes would fail", what, c)
		}
	}
	var mods map[string]string
	for _, v := range slices.Sorted(maps.Keys(with.vtabs)) {
		if without.vtabs[v] {
			continue
		}
		if mods == nil {
			var err error
			if mods, err = modules(ctx, q); err != nil {
				return err
			}
		}
		m, ok := mods[v]
		switch {
		case !ok:
			return fmt.Errorf("watcher: %s reads a virtual table whose module it cannot name: another program that writes the table may not have it", what)
		case !slices.Contains(sqliteModules, m) && !strings.HasPrefix(m, "pragma_"):
			return fmt.Errorf("watcher: %s reads a virtual table of module %s, a module of this program: another program that writes the table would not have it, and its writes would fail", what, m)
		}
	}
	return nil
}

// usingModule finds the module in the SQL of a virtual table.
var usingModule = regexp.MustCompile(`(?is)^\s*CREATE\s+VIRTUAL\s+TABLE\s.*?\sUSING\s+["'\x60\[]?([A-Za-z0-9_]+)`)

// modules gives the module of each virtual table of the connection that a
// statement may read, by the name EXPLAIN gives it (deps.vtabs): the tables
// of the main database, and the modules used by their names, as
// table-valued functions are.
func modules(ctx context.Context, q querier) (map[string]string, error) {
	type named struct{ stmt, module string }
	var list []named
	rows, err := q.QueryContext(ctx, `SELECT name FROM pragma_module_list`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, named{`SELECT 1 FROM ` + ident(m), lower(m)})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = q.QueryContext(ctx, `SELECT name, sql FROM main.sqlite_schema WHERE type = 'table' AND sql LIKE 'CREATE VIRTUAL TABLE%'`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name string
		var s sql.NullString
		if err := rows.Scan(&name, &s); err != nil {
			rows.Close()
			return nil, err
		}
		if m := usingModule.FindStringSubmatch(s.String); m != nil {
			list = append(list, named{`SELECT 1 FROM main.` + ident(name), lower(m[1])})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, n := range list {
		d, err := depsOf(ctx, q, n.stmt)
		if err != nil {
			continue // a module that is not used by its name
		}
		for v := range d.vtabs {
			out[v] = n.module
		}
	}
	return out, nil
}
