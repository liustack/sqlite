// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mq "github.com/liustack/sqlite/queue"
)

// The writes of a queue are statements group commit merges: with many
// goroutines pushing and popping, they share commits, no call gets database
// is locked, and the WAL stays within what the driver lets it grow to with
// readers on it (wallimit.go: the limit, and a quarter more before the next
// try).
func TestQueueMerges(t *testing.T) {
	p := mPath(t)
	db := mOpen(t, "file:"+p+"?_pragma=journal_mode(wal)")
	db.SetMaxOpenConns(32)
	q, err := mq.New(t.Context(), db, "jobs")
	if err != nil {
		t.Fatal(err)
	}
	sc, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var wl *writeLock
	sc.Raw(func(dc any) error { wl = dc.(*conn).wl; return nil })
	sc.Close()
	commits0, merged0 := wl.stats.commits.Load(), wl.stats.merged.Load()

	// The 64 that push outrun the 16 that pop: what is left is taken after.
	d := time.Second
	if testing.Short() {
		d = 200 * time.Millisecond
	}
	pushing, cancelPush := context.WithTimeout(t.Context(), d)
	defer cancelPush()
	popping, cancelPop := context.WithCancel(t.Context())
	defer cancelPop()
	var pushed, popped atomic.Int64
	var pushers, poppers sync.WaitGroup
	for range 64 {
		pushers.Go(func() {
			for pushing.Err() == nil {
				if err := q.Push(context.Background(), db, []byte("x")); err != nil {
					t.Errorf("Push: %v", err)
					return
				}
				pushed.Add(1)
			}
		})
	}
	for range 16 {
		poppers.Go(func() {
			for {
				m, err := q.Pop(popping)
				if err != nil {
					if popping.Err() == nil {
						t.Errorf("Pop: %v", err)
					}
					return
				}
				if err := m.Ack(context.Background()); err != nil {
					t.Errorf("Ack: %v", err)
					return
				}
				popped.Add(1)
			}
		})
	}
	pushers.Wait()
	for deadline := time.Now().Add(time.Minute); popped.Load() < pushed.Load(); {
		if t.Failed() || time.Now().After(deadline) {
			t.Fatalf("%d of %d messages taken", popped.Load(), pushed.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancelPop()
	poppers.Wait()
	if n := mCount(t, db, `SELECT count(*) FROM `+mq.DefaultTable); n != 0 {
		t.Fatalf("%d rows left", n)
	}
	commits, merged := wl.stats.commits.Load()-commits0, wl.stats.merged.Load()-merged0
	t.Logf("%d messages in %v: %d of the %d writes were merged into %d commits", pushed.Load(), d, merged, 3*pushed.Load(), commits)
	if merged < pushed.Load() {
		t.Errorf("%d statements merged for %d messages: the writes of the queue do not merge", merged, pushed.Load())
	}
	fi, err := os.Stat(p + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() > defaultWALLimit*3/2 {
		t.Errorf("the WAL is %d bytes: want it under %d", fi.Size(), defaultWALLimit*3/2)
	}
}
