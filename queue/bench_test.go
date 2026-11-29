// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// The benchmarks say how many messages of 100 bytes a second go through a
// queue in WAL mode, with 1, 16 and 64 goroutines:
//
//	go test -run '^$' -bench . -benchtime 3s ./queue
//
// QUEUE_BENCH_SYNC is the synchronous setting, full if not set. The pool
// keeps a connection for each goroutine: one that closes and opens them
// (the default of database/sql keeps 2) is several times slower.

var benchBody = make([]byte, 100)

func benchQueue(b *testing.B, goroutines int) (*sql.DB, *Queue) {
	b.Helper()
	mode := os.Getenv("QUEUE_BENCH_SYNC")
	if mode == "" {
		mode = "full"
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(b.TempDir(), "q.db"))+
		"?_pragma=journal_mode(wal)&_pragma=synchronous("+mode+")")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(2*goroutines + 4)
	db.SetMaxIdleConns(2*goroutines + 4)
	q, err := New(b.Context(), db, "bench")
	if err != nil {
		b.Fatal(err)
	}
	return db, q
}

// fill pushes n messages in transactions of 1000.
func fill(b *testing.B, db *sql.DB, q *Queue, n int) {
	b.Helper()
	for n > 0 {
		tx, err := db.Begin()
		if err != nil {
			b.Fatal(err)
		}
		for i := min(n, 1000); i > 0; i-- {
			if err := q.Push(b.Context(), tx, benchBody); err != nil {
				b.Fatal(err)
			}
			n--
		}
		if err := tx.Commit(); err != nil {
			b.Fatal(err)
		}
	}
}

// drain takes and confirms messages with the given number of goroutines
// until n are done.
func drain(b *testing.B, q *Queue, goroutines, n int) *sync.WaitGroup {
	ctx, cancel := context.WithCancel(context.Background())
	b.Cleanup(cancel)
	var left atomic.Int64
	left.Store(int64(n))
	var wg sync.WaitGroup
	for range goroutines {
		wg.Go(func() {
			for {
				m, err := q.Pop(ctx)
				if err != nil {
					if ctx.Err() == nil {
						b.Error(err)
					}
					return
				}
				if err := m.Ack(context.Background()); err != nil {
					b.Error(err)
				}
				if left.Add(-1) <= 0 {
					cancel()
				}
			}
		})
	}
	return &wg
}

// pushAll pushes n messages with the given number of goroutines, each in a
// transaction of its own.
func pushAll(b *testing.B, db *sql.DB, q *Queue, goroutines, n int) *sync.WaitGroup {
	var next atomic.Int64
	var wg sync.WaitGroup
	for range goroutines {
		wg.Go(func() {
			for next.Add(1) <= int64(n) {
				if err := q.Push(context.Background(), db, benchBody); err != nil {
					b.Error(err)
					return
				}
			}
		})
	}
	return &wg
}

func perSecond(b *testing.B) {
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "msg/s")
}

var benchGoroutines = []int{1, 16, 64}

// BenchmarkPush: each goroutine pushes one message at a time.
func BenchmarkPush(b *testing.B) {
	for _, g := range benchGoroutines {
		b.Run(fmt.Sprint("goroutines=", g), func(b *testing.B) {
			db, q := benchQueue(b, g)
			b.ResetTimer()
			pushAll(b, db, q, g, b.N).Wait()
			perSecond(b)
		})
	}
}

// BenchmarkPushTx: one goroutine pushes 1000 messages in each transaction.
func BenchmarkPushTx(b *testing.B) {
	db, q := benchQueue(b, 1)
	b.ResetTimer()
	fill(b, db, q, b.N)
	perSecond(b)
}

// BenchmarkPopAck: the messages are there, and each goroutine takes one and
// confirms it.
func BenchmarkPopAck(b *testing.B) {
	for _, g := range benchGoroutines {
		b.Run(fmt.Sprint("goroutines=", g), func(b *testing.B) {
			db, q := benchQueue(b, g)
			fill(b, db, q, b.N)
			b.ResetTimer()
			drain(b, q, g, b.N).Wait()
			perSecond(b)
		})
	}
}

// BenchmarkThrough: as many goroutines push as take and confirm, at the same
// time, until every message went through.
func BenchmarkThrough(b *testing.B) {
	for _, g := range benchGoroutines {
		b.Run(fmt.Sprint("goroutines=", g), func(b *testing.B) {
			db, q := benchQueue(b, g)
			b.ResetTimer()
			popped := drain(b, q, g, b.N)
			pushAll(b, db, q, g, b.N).Wait()
			popped.Wait()
			perSecond(b)
		})
	}
}
