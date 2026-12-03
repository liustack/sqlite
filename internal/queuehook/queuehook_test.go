// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queuehook

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Whoever reads after Wait and sleeps on the channel misses no Fire, with
// many that wait and one that fires as fast as it can.
func TestSignalNoLostWake(t *testing.T) {
	const last = 200000
	var s Signal
	var val atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for {
				_, ch := s.Wait()
				if val.Load() == last {
					return
				}
				select {
				case <-ch:
				case <-time.After(5 * time.Second):
					t.Errorf("no signal for 5 s with the value at %d of %d", val.Load(), last)
					return
				}
			}
		})
	}
	for i := int64(1); i <= last; i++ {
		val.Store(i)
		s.Fire()
	}
	wg.Wait()
}

// The count moves with each Fire, and a channel handed out before a Fire is
// closed by it.
func TestSignalCount(t *testing.T) {
	var s Signal
	n0, ch := s.Wait()
	select {
	case <-ch:
		t.Fatal("closed before any Fire")
	default:
	}
	s.Fire()
	select {
	case <-ch:
	default:
		t.Fatal("not closed by Fire")
	}
	n1, ch := s.Wait()
	if n1 == n0 {
		t.Fatal("the count did not move")
	}
	select {
	case <-ch:
		t.Fatal("the channel after a Fire is closed")
	default:
	}
	s.Fire() // with no one waiting since the last Wait but this one
	if n2, _ := s.Wait(); n2 == n1 {
		t.Fatal("the count did not move")
	}
}

// A queue is registered once, whatever case of letters its table is named
// in, and the queues come sorted by table and then name.
func TestQueues(t *testing.T) {
	var s Queues
	if q := s.All(); len(q) != 0 {
		t.Fatalf("%d queues at first", len(q))
	}
	b := s.Of("jobs", "b", "q.db")
	a := s.Of("jobs", "a", "q.db")
	s.Of("_liustack_queue", "x", "q.db")
	if s.Of("JOBS", "b", "q.db") != b {
		t.Fatal("the table in other cases of letters made another queue")
	}
	if s.Of("jobs", "B", "q.db") == b {
		t.Fatal("a name in other cases of letters is the same queue")
	}
	var got []string
	for _, q := range s.All() {
		got = append(got, q.Table+"/"+q.Name)
	}
	if want := "_liustack_queue/x jobs/B jobs/a jobs/b"; strings.Join(got, " ") != want {
		t.Fatalf("queues %v, want %s", got, want)
	}
	if a.Counted() != nil {
		t.Fatal("counted before any Count")
	}
	at := time.Now()
	a.Count(at, []Backlog{{Sub: "", Waiting: 3}})
	if c := a.Counted(); c == nil || !c.At.Equal(at) || len(c.Subs) != 1 || c.Subs[0].Waiting != 3 {
		t.Fatalf("counted %+v", c)
	}
}
