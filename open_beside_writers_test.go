// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite

import (
	"database/sql"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// In a rollback journal mode a writer holds the file exclusively for the
// whole of its commit, and writers that commit one after another leave it
// free for some microseconds in between. A connection that reads the file
// for the first time needs it then: it waits its turn among the writers,
// and does not sleep in the hope of waking in such a gap. fullfsync makes a
// commit as slow on darwin as it is on other disks. Every
// connection that can write reads the file as it opens, for the journal
// mode: with none in the DSN the file is in WAL mode, where that waits for
// no writer.
func TestOpenBesideWriters(t *testing.T) {
	for _, tc := range []struct{ name, params string }{
		// The PRAGMA reads the schema as the connection opens.
		{"pragma", "?_pragma=journal_mode(PERSIST)&_pragma=fullfsync(1)"},
		// The DSN names no journal mode: the connection asks for WAL as it
		// opens, which reads the file.
		{"default", "?_pragma=fullfsync(1)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := "file:" + mPath(t) + tc.params
			db := mOpen(t, dsn)
			db.SetMaxOpenConns(8)
			db.SetMaxIdleConns(8)
			mExec(t, db, `CREATE TABLE t (x)`)
			var stop atomic.Bool
			var wg sync.WaitGroup
			defer wg.Wait()
			defer stop.Store(true)
			for range 8 {
				wg.Go(func() {
					for !stop.Load() {
						if _, err := db.Exec(`INSERT INTO t VALUES (zeroblob(700))`); err != nil {
							t.Errorf("a writer: %v", err)
							return
						}
					}
				})
			}
			for i := range 20 {
				start := time.Now()
				fresh, err := sql.Open("sqlite", dsn)
				if err != nil {
					t.Fatal(err)
				}
				_, err = fresh.Exec(`INSERT INTO t VALUES (0)`)
				fresh.Close()
				if err != nil {
					t.Fatalf("connection %d after %v: %v", i, time.Since(start), err)
				}
				if d := time.Since(start); d > 2*time.Second {
					t.Fatalf("connection %d took %v to open and write", i, d)
				}
			}
		})
	}
}
