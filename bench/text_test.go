// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package bench

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

// BenchmarkLike matches every one of 100k names against a LIKE with a
// leading wildcard and runs string functions on the rows that match.
func BenchmarkLike(b *testing.B) {
	db := fixture(b, "items", fillItems)
	want := int64(0)
	for i := 1; i <= pointRows; i++ {
		if strings.Contains(fmt.Sprintf("item-%015d", i), "12") {
			want++
		}
	}
	st := prepare(b, db, `SELECT count(*), sum(length(upper(substr(name, 2, 6)) || replace(name, 'i', 'q'))) FROM items WHERE name LIKE '%12%'`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var n, s int64
		if err := st.QueryRow().Scan(&n, &s); err != nil {
			b.Fatal(err)
		}
		if n != want {
			b.Fatalf("%d rows, want %d", n, want)
		}
	}
}

func fillItemsNameIndex(tb testing.TB, db *sql.DB) {
	fillItems(tb, db)
	exec(tb, db, `CREATE INDEX items_name ON items(name)`)
}

// BenchmarkNameIndex finds one row by its text key through an index, so
// each step down the b-tree compares two strings.
func BenchmarkNameIndex(b *testing.B) {
	db := fixture(b, "items-name-index", fillItemsNameIndex)
	st := prepare(b, db, `SELECT id FROM items WHERE name = ?`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		k := (i*7919)%pointRows + 1
		var id int64
		if err := st.QueryRow(fmt.Sprintf("item-%015d", k)).Scan(&id); err != nil {
			b.Fatal(err)
		}
		if id != int64(k) {
			b.Fatalf("row %d: id %d", k, id)
		}
	}
}
