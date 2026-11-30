// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package sqlite

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mq "github.com/liustack/sqlite/queue"
)

// The statement of Publish is one group commit merges: with many goroutines
// publishing, they share commits and no call gets database is locked. So it
// is with named subscriptions, where the statement writes a row for each,
// and with a key, where it reads the table first.
func TestQueueMerges(t *testing.T) {
	for _, c := range []struct {
		name string
		subs []string
		key  bool
	}{
		{name: "default subscription"},
		{name: "subscriptions", subs: []string{"a", "b", "c"}},
		{name: "keys", key: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := mOpen(t, "file:"+mPath(t))
			db.SetMaxOpenConns(64)
			var opts []mq.Option
			if c.subs != nil {
				opts = append(opts, mq.Subscriptions(c.subs...))
			}
			q, err := mq.New(t.Context(), db, "jobs", opts...)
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

			d := time.Second
			if testing.Short() {
				d = 200 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), d)
			defer cancel()
			var published atomic.Int64
			var wg sync.WaitGroup
			for g := range 64 {
				wg.Go(func() {
					for i := 0; ctx.Err() == nil; i++ {
						var popts []mq.PublishOption
						if c.key {
							popts = append(popts, mq.Dedup(fmt.Sprint(g, "-", i)))
						}
						if err := q.Publish(context.Background(), []byte("x"), popts...); err != nil {
							t.Errorf("Publish: %v", err)
							return
						}
						published.Add(1)
					}
				})
			}
			wg.Wait()
			n := published.Load()
			commits, merged := wl.stats.commits.Load()-commits0, wl.stats.merged.Load()-merged0
			t.Logf("%d messages in %v: %d of them were merged into %d commits", n, d, merged, commits)
			if merged < n/2 {
				t.Errorf("%d of %d Publish calls merged: the statement of Publish does not merge", merged, n)
			}
			rows := n * int64(max(1, len(c.subs)))
			if got := mCount(t, db, `SELECT count(*) FROM _liustack_queue`); int64(got) != rows {
				t.Errorf("%d rows, want %d", got, rows)
			}
		})
	}
}
