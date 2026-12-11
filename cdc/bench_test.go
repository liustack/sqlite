// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package cdc

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liustack/sqlite"
	"github.com/liustack/sqlite/queue"
)

// The benchmarks say what a watched table costs:
//
//	go test -run '^$' -bench . -benchtime 3s ./cdc
//
// BenchmarkWrite is the writes a second to a table of its own, one row for
// each call, with synchronous=FULL: with no Watch, with a Watch and one
// subscription that nothing consumes, and with that subscription consumed
// by one Consume. BenchmarkDelivery is the time from an insert to a Follow
// of the same process getting its change, one insert at a time.
//
// The checks of the triggers run each minute here, not each 100 ms as in the
// other tests.

func benchDB(b *testing.B) *sql.DB {
	b.Helper()
	old := checkEvery
	checkEvery = time.Minute
	b.Cleanup(func() { checkEvery = old })
	db, err := sqlite.Open("file:" + filepath.ToSlash(filepath.Join(b.TempDir(), "w.db")) + "?_pragma=synchronous(full)")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE orders (id INTEGER PRIMARY KEY, status TEXT, total REAL, note TEXT, data BLOB)`); err != nil {
		b.Fatal(err)
	}
	return db
}

// BenchmarkWrite: each goroutine inserts one row at a time.
func BenchmarkWrite(b *testing.B) {
	for _, mode := range []string{"plain", "watch", "watch+consume"} {
		for _, g := range []int{1, 64} {
			b.Run(fmt.Sprintf("%s/goroutines=%d", mode, g), func(b *testing.B) {
				db := benchDB(b)
				ctx, cancel := context.WithCancel(b.Context())
				var consuming sync.WaitGroup
				defer func() {
					cancel()
					consuming.Wait()
				}()
				if mode != "plain" {
					q, err := Watch(ctx, db, "orders")
					if err != nil {
						b.Fatal(err)
					}
					sub, err := q.Subscribe(ctx, "bench")
					if err != nil {
						b.Fatal(err)
					}
					if mode == "watch+consume" {
						consuming.Go(func() {
							sub.Consume(ctx, func(context.Context, *queue.Message) error { return nil })
						})
					}
				}
				var next atomic.Int64
				var wg sync.WaitGroup
				c0 := commits()
				b.ResetTimer()
				for range g {
					wg.Go(func() {
						for next.Add(1) <= int64(b.N) {
							if _, err := db.Exec(`INSERT INTO orders (status, total) VALUES ('new', 1.5)`); err != nil {
								b.Error(err)
								return
							}
						}
					})
				}
				wg.Wait()
				b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "writes/s")
				b.ReportMetric(float64(commits()-c0)/float64(b.N), "commits/write")
			})
		}
	}
}

// BenchmarkDelivery: insert a row, wait until a Follow of the same process
// has its change, and insert the next. It reports the median and the 99th
// percentile of two times, in microseconds: from just before the insert, and
// from the return of the insert. A change can reach Follow before the insert
// returns, so the second can be below zero. Run it with -benchtime 5000x or so,
// as the percentiles need many rows.
func BenchmarkDelivery(b *testing.B) {
	db := benchDB(b)
	ctx, cancel := context.WithCancel(b.Context())
	defer cancel()
	q, err := Watch(ctx, db, "orders")
	if err != nil {
		b.Fatal(err)
	}
	if _, err := q.Subscribe(ctx, "bench"); err != nil {
		b.Fatal(err)
	}
	pos, err := q.Last(ctx)
	if err != nil {
		b.Fatal(err)
	}
	got := make(chan time.Time, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		q.Follow(ctx, pos, func(ms []*queue.Message, _ queue.Pos) error {
			now := time.Now()
			for range ms {
				got <- now
			}
			return nil
		})
	}()
	defer func() {
		cancel()
		<-done
	}()
	fromStart := make([]float64, 0, b.N)
	fromReturn := make([]float64, 0, b.N)
	b.ResetTimer()
	for range b.N {
		start := time.Now()
		if _, err := db.Exec(`INSERT INTO orders (status, total) VALUES ('new', 1.5)`); err != nil {
			b.Fatal(err)
		}
		ret := time.Now()
		select {
		case at := <-got:
			fromStart = append(fromStart, float64(at.Sub(start).Microseconds()))
			fromReturn = append(fromReturn, float64(at.Sub(ret).Microseconds()))
		case <-time.After(10 * time.Second):
			b.Fatal("no change after 10 seconds")
		}
	}
	b.StopTimer()
	pct := func(v []float64, p float64) float64 {
		slices.Sort(v)
		return v[min(len(v)-1, int(float64(len(v))*p))]
	}
	b.ReportMetric(pct(fromStart, 0.5), "start-p50-us")
	b.ReportMetric(pct(fromStart, 0.99), "start-p99-us")
	b.ReportMetric(pct(fromReturn, 0.5), "return-p50-us")
	b.ReportMetric(pct(fromReturn, 0.99), "return-p99-us")
}

// commits is the number of transactions the driver committed on all files
// so far.
func commits() int64 {
	var n int64
	for _, f := range sqlite.Stats().Files {
		n += f.Writes.Commits
	}
	return n
}
