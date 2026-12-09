// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build unix

package queue

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/liustack/sqlite/internal/procstat"
)

// cpuTime is procstat.CPU, failing t when it fails.
func cpuTime(t *testing.T) time.Duration {
	t.Helper()
	d, err := procstat.CPU()
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// A Consume with nothing to do uses next to no CPU: it looks for messages
// once a second, and the commits of its own process wake it. It handles a
// message before the second that is measured and one after, so it ran all
// along. CPU time is that of the process: a second in which the Consume
// only looked for messages, for less time than the bound in all, and the
// process used more, is measured again, up to three times. A second in
// which the Consume did more fails at once.
func TestIdleCPU(t *testing.T) {
	db := openDB(t)
	q := newQueue(t, db, "jobs")
	handled := make(chan string, 1)
	var mu sync.Mutex
	var steps []traceStep
	counting := false
	r := consume(t, q, func(_ context.Context, m *Message) error {
		handled <- string(m.Body)
		return nil
	}, consumeFunc(func(c *consumeConfig) {
		c.trace = func(step string, start time.Time, d time.Duration) {
			mu.Lock()
			if counting {
				steps = append(steps, traceStep{step, start, d})
			}
			mu.Unlock()
		}
	}))
	publish(t, q, "before")
	if b := recv(t, handled, "a message is handled before"); b != "before" {
		t.Fatalf("handled %q", b)
	}
	// Past its result, and the first round of cleanup.
	eventually(t, 5*time.Second, "the message is gone", func() bool {
		return count(t, db, `SELECT count(*) FROM `+view(defaultTable)) == 0
	})
	waitRounds()
	for n := 1; ; n++ {
		runtime.GC()
		mu.Lock()
		counting, steps = true, nil
		mu.Unlock()
		used, start := cpuTime(t), time.Now()
		time.Sleep(time.Second)
		used, wall := cpuTime(t)-used, time.Since(start)
		mu.Lock()
		counting = false
		did := steps
		mu.Unlock()
		// What the Consume did, and how long it ran, which is the most
		// CPU it could use: it waits in sleep, and runs each other step on
		// one goroutine.
		var looks int
		var ran time.Duration
		var what []string
		for _, s := range did {
			what = append(what, fmt.Sprintf("%s at %v for %v", s.step, s.start.Sub(start).Round(100*time.Microsecond), s.d.Round(100*time.Microsecond)))
			switch s.step {
			case "next":
				looks++
				ran += s.d
			case "sleep", "deadline":
			default:
				looks = -1
			}
		}
		t.Logf("%v of CPU in %v. The Consume: %s", used, wall, strings.Join(what, ", "))
		if used <= wall/50 {
			break
		}
		msg := fmt.Sprintf("an idle Consume used %v of CPU in %v, want less than 2%%", used, wall)
		if looks < 0 || looks > 2 || ran > wall/50 || n == 3 {
			t.Fatal(msg)
		}
		t.Logf("%s: the Consume only looked for messages, for %v in all, and the rest is other code of the process: measured again", msg, ran)
	}
	r.alive(t)
	publish(t, q, "after")
	if b := recv(t, handled, "a message is handled after"); b != "after" {
		t.Fatalf("handled %q", b)
	}
}
