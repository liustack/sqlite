// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/liustack/sqlite"
)

// The benchmarks say how many messages of 100 bytes a second go through a
// queue in WAL mode:
//
//	go test -run '^$' -bench . -benchtime 3s ./queue
//
// QUEUE_BENCH_SYNC is the synchronous setting, full if not set. The
// database is opened with sqlite.Open, as the docs do: its pool keeps a
// connection for each goroutine and worker.

var benchBody = make([]byte, 100)

func benchQueue(b *testing.B) *Queue {
	b.Helper()
	mode := os.Getenv("QUEUE_BENCH_SYNC")
	if mode == "" {
		mode = "full"
	}
	db, err := sqlite.Open("file:" + filepath.ToSlash(filepath.Join(b.TempDir(), "q.db")) + "?_pragma=synchronous(" + mode + ")")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		waitRounds()
		db.Close()
	})
	q, err := New(b.Context(), db, "bench")
	if err != nil {
		b.Fatal(err)
	}
	return q
}

// fill publishes n messages in transactions of 1000.
func fill(b *testing.B, q *Queue, n int) {
	b.Helper()
	for n > 0 {
		tx, err := q.db.Begin()
		if err != nil {
			b.Fatal(err)
		}
		for i := min(n, 1000); i > 0; i-- {
			if err := q.PublishTx(b.Context(), tx, benchBody); err != nil {
				b.Fatal(err)
			}
			n--
		}
		if err := tx.Commit(); err != nil {
			b.Fatal(err)
		}
	}
}

// publishAll publishes n messages with the given number of goroutines, each
// message a write of its own.
func publishAll(b *testing.B, q *Queue, goroutines, n int) *sync.WaitGroup {
	var next atomic.Int64
	var wg sync.WaitGroup
	for range goroutines {
		wg.Go(func() {
			for next.Add(1) <= int64(n) {
				if err := q.Publish(context.Background(), benchBody); err != nil {
					b.Error(err)
					return
				}
			}
		})
	}
	return &wg
}

// consumeAll runs Consume with the given number of workers until n
// messages are handled, and returns once Consume returned: once the
// results are written.
func consumeAll(b *testing.B, q *Queue, workers, n int) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var left atomic.Int64
	left.Store(int64(n))
	err := q.Consume(ctx, func(context.Context, *Message) error {
		if left.Add(-1) == 0 {
			cancel()
		}
		return nil
	}, Workers(workers))
	if err != nil {
		b.Fatal(err)
	}
}

func perSecond(b *testing.B) {
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "msg/s")
}

var benchGoroutines = []int{1, 16, 64}

// BenchmarkPublish: each goroutine publishes one message at a time.
func BenchmarkPublish(b *testing.B) {
	for _, g := range benchGoroutines {
		b.Run(fmt.Sprint("goroutines=", g), func(b *testing.B) {
			q := benchQueue(b)
			b.ResetTimer()
			publishAll(b, q, g, b.N).Wait()
			perSecond(b)
		})
	}
}

// BenchmarkPublishTx: one goroutine publishes 1000 messages in each
// transaction.
func BenchmarkPublishTx(b *testing.B) {
	q := benchQueue(b)
	b.ResetTimer()
	fill(b, q, b.N)
	perSecond(b)
}

// BenchmarkConsume: the messages are there, and Consume takes and handles
// them with 1, 16 and 64 workers, each result a write of its own.
func BenchmarkConsume(b *testing.B) {
	for _, w := range benchGoroutines {
		b.Run(fmt.Sprint("workers=", w), func(b *testing.B) {
			q := benchQueue(b)
			fill(b, q, b.N)
			b.ResetTimer()
			consumeAll(b, q, w, b.N)
			perSecond(b)
		})
	}
}

// BenchmarkThrough: as many goroutines publish as Consume has workers, at
// the same time, until every message went through.
func BenchmarkThrough(b *testing.B) {
	for _, g := range benchGoroutines {
		b.Run(fmt.Sprint("goroutines=", g), func(b *testing.B) {
			q := benchQueue(b)
			b.ResetTimer()
			published := publishAll(b, q, g, b.N)
			consumeAll(b, q, g, b.N)
			published.Wait()
			perSecond(b)
		})
	}
}
