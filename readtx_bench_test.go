// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// BenchmarkReadTx runs, in each goroutine of b.RunParallel, transactions
// that read three rows by key: marked read-only, as the docs ask, and as a
// plain BEGIN where the DSN says _txlock=deferred, which SQLite starts
// without a lock.
func BenchmarkReadTx(b *testing.B) {
	for _, mode := range []string{"readonly", "deferred"} {
		b.Run(mode, func(b *testing.B) {
			name := "file:" + filepath.ToSlash(filepath.Join(b.TempDir(), "bench.db"))
			if mode == "deferred" {
				name += "?_txlock=deferred"
			}
			db, err := Open(name)
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT);
				INSERT INTO t(v) WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM s WHERE i < 1000) SELECT 'row ' || i FROM s`); err != nil {
				b.Fatal(err)
			}
			opts := &sql.TxOptions{ReadOnly: mode == "readonly"}
			b.RunParallel(func(pb *testing.PB) {
				var v string
				for i := 0; pb.Next(); i++ {
					tx, err := db.BeginTx(b.Context(), opts)
					if err != nil {
						b.Fatal(err)
					}
					for k := range 3 {
						if err := tx.QueryRow(`SELECT v FROM t WHERE id = ?`, (i*3+k)%1000+1).Scan(&v); err != nil {
							b.Fatal(err)
						}
					}
					if err := tx.Commit(); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
