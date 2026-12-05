// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/liustack/sqlite"
)

// The case of issue #4: a program hands an agent a database that only
// reads. Its init attaches a second file, and the rules allow SELECT, reads
// and what NeededByDriver allows, with no ATTACH at all and defensive mode.
// The agent reads across both files, and cannot attach, detach, write or run
// a PRAGMA. The program writes through its own database of the file.
func TestReadOnlyAgent(t *testing.T) {
	dir := t.TempDir()
	main, aux := filepath.Join(dir, "app.db"), filepath.Join(dir, "aux.db")
	app := openDB(t, main)
	if _, err := app.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES (1), (2);
		ATTACH ? AS aux; CREATE TABLE aux.u(y); INSERT INTO aux.u VALUES (10); DETACH aux`, aux); err != nil {
		t.Fatal(err)
	}
	app.Close()
	app = openDB(t, main)

	agent, err := sqlite.Open(main,
		sqlite.WithInit(func(ctx context.Context, c sqlite.InitConn) error {
			_, err := c.ExecContext(ctx, "ATTACH ? AS aux", aux)
			return err
		}),
		sqlite.WithAuthorizer(func(action sqlite.AuthAction, arg3, arg4, schema, trigger string) (sqlite.AuthResult, error) {
			switch {
			case action == sqlite.ActionSelect, action == sqlite.ActionRead,
				sqlite.NeededByDriver(action, arg3, arg4):
				return sqlite.AuthAllow, nil
			}
			return sqlite.AuthDeny, nil
		}),
		sqlite.WithLimit(sqlite.LimitAttached, 0),
		sqlite.WithDefensive())
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()

	rows, err := agent.Query(`SELECT t.x, u.y FROM t, aux.u ORDER BY t.x`)
	if err != nil {
		t.Fatal(err)
	}
	var got [][2]int
	for rows.Next() {
		var x, y int
		if err := rows.Scan(&x, &y); err != nil {
			t.Fatal(err)
		}
		got = append(got, [2]int{x, y})
	}
	rows.Close()
	if len(got) != 2 || got[0] != [2]int{1, 10} || got[1] != [2]int{2, 10} {
		t.Fatalf("read %v", got)
	}
	// A transaction that only reads works too.
	tx, err := agent.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := tx.QueryRow(`SELECT y FROM aux.u`).Scan(&n); err != nil || n != 10 {
		t.Fatalf("in a transaction: %d %v", n, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`ATTACH '` + filepath.Join(dir, "other.db") + `' AS other`,
		`DETACH aux`,
		`INSERT INTO t VALUES (3)`,
		`UPDATE aux.u SET y = 11`,
		`DELETE FROM t`,
		`CREATE TABLE v(z)`,
		`PRAGMA user_version = 1`,
		`PRAGMA user_version`,
		`PRAGMA writable_schema = ON`,
		`PRAGMA journal_mode = DELETE`,
	} {
		if _, err := agent.Exec(q); err == nil {
			t.Errorf("%s ran", q)
		}
	}
	// The program writes beside the agent.
	if _, err := app.Exec(`INSERT INTO t VALUES (3)`); err != nil {
		t.Fatal(err)
	}
	if err := agent.QueryRow(`SELECT x FROM t WHERE x = 3`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("the program's write: %d %v", n, err)
	}
}
