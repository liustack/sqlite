// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// The benchmarks of queue/bench_test.go against honker, through its Go
// binding (packages/honker-go of the honker repository, which uses
// mattn/go-sqlite3 and honker's loadable extension): messages of 100 bytes,
// WAL mode, the pool with a connection for each goroutine.
//
//	HONKER_EXT   path of libhonker_ext.so
//	HONKER_SYNC  normal (honker's own setting, the default) or full. The
//	             binding sets synchronous=NORMAL on every connection with
//	             no option for another: for full, the copy of the binding
//	             used here reads this variable (see build.sh).
//
// A call that fails (database is locked) is counted and made again, so that
// a run goes to its end: "errors/op" says how many there were.
package honkerbench

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	honker "github.com/russellromney/honker-go"
)

var (
	body       = strings.Repeat("x", 100)
	goroutines = []int{1, 16, 64}
	errs       atomic.Int64
)

func open(b *testing.B, g int) (*honker.Database, *honker.Queue) {
	b.Helper()
	ext := os.Getenv("HONKER_EXT")
	if ext == "" {
		b.Fatal("HONKER_EXT is not set")
	}
	db, err := honker.Open(filepath.Join(b.TempDir(), "q.db"), ext)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { db.Close() })
	db.Raw().SetMaxOpenConns(2*g + 4)
	db.Raw().SetMaxIdleConns(2*g + 4)
	var mode int
	if err := db.Raw().QueryRow(`PRAGMA synchronous`).Scan(&mode); err != nil {
		b.Fatal(err)
	}
	want := map[string]int{"": 1, "normal": 1, "full": 2}[os.Getenv("HONKER_SYNC")]
	if mode != want {
		b.Fatalf("synchronous is %d, want %d", mode, want)
	}
	errs.Store(0)
	return db, db.Queue("bench", honker.QueueOptions{MaxAttempts: 10})
}

func report(b *testing.B) {
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "msg/s")
	b.ReportMetric(float64(errs.Load())/float64(b.N), "errors/op")
}

// fill enqueues n messages in transactions of 1000.
func fill(b *testing.B, db *honker.Database, q *honker.Queue, n int) {
	b.Helper()
	for n > 0 {
		tx, err := db.Begin()
		if err != nil {
			b.Fatal(err)
		}
		k := min(n, 1000)
		for range k {
			if _, err := q.EnqueueTx(tx, body, honker.EnqueueOptions{}); err != nil {
				b.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			b.Fatal(err)
		}
		n -= k
	}
}

// pushAll starts g goroutines that enqueue n messages between them, one in
// each call.
func pushAll(b *testing.B, q *honker.Queue, g, n int) *sync.WaitGroup {
	var left atomic.Int64
	left.Store(int64(n))
	var wg sync.WaitGroup
	for range g {
		wg.Go(func() {
			for left.Add(-1) >= 0 {
				for {
					if _, err := q.Enqueue(body, honker.EnqueueOptions{}); err == nil {
						break
					}
					if errs.Add(1) > int64(n)+1000 {
						b.Error("too many errors")
						return
					}
				}
			}
		})
	}
	return &wg
}

// drain starts g goroutines that claim n messages between them and
// acknowledge each.
func drain(b *testing.B, q *honker.Queue, g, n int) *sync.WaitGroup {
	ctx, cancel := context.WithCancel(context.Background())
	b.Cleanup(cancel)
	var taken atomic.Int64
	var wg sync.WaitGroup
	for i := range g {
		wg.Go(func() {
			w := q.ClaimWaker()
			defer w.Close()
			id := fmt.Sprint("w", i)
			for {
				job, err := w.Next(ctx, id)
				if err != nil {
					if errs.Add(1) > int64(n)+1000 {
						b.Error("too many errors")
						return
					}
					continue
				}
				if job == nil {
					return // ctx is done
				}
				for {
					if _, err := job.Ack(); err == nil {
						break
					}
					if errs.Add(1) > int64(n)+1000 {
						b.Error("too many errors")
						return
					}
				}
				if int(taken.Add(1)) >= n {
					cancel()
					return
				}
			}
		})
	}
	return &wg
}

func BenchmarkPush(b *testing.B) {
	for _, g := range goroutines {
		b.Run(fmt.Sprint("goroutines=", g), func(b *testing.B) {
			_, q := open(b, g)
			b.ResetTimer()
			pushAll(b, q, g, b.N).Wait()
			report(b)
		})
	}
}

func BenchmarkPushTx(b *testing.B) {
	db, q := open(b, 1)
	b.ResetTimer()
	fill(b, db, q, b.N)
	report(b)
}

func BenchmarkPopAck(b *testing.B) {
	for _, g := range goroutines {
		b.Run(fmt.Sprint("goroutines=", g), func(b *testing.B) {
			db, q := open(b, g)
			fill(b, db, q, b.N)
			b.ResetTimer()
			drain(b, q, g, b.N).Wait()
			report(b)
		})
	}
}

func BenchmarkThrough(b *testing.B) {
	for _, g := range goroutines {
		b.Run(fmt.Sprint("goroutines=", g), func(b *testing.B) {
			_, q := open(b, g)
			b.ResetTimer()
			popped := drain(b, q, g, b.N)
			pushAll(b, q, g, b.N).Wait()
			popped.Wait()
			report(b)
		})
	}
}
