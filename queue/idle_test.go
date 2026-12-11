// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build unix

package queue

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"runtime/pprof"
	"strings"
	"sync"
	"syscall"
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
	// The seconds measured again run under the CPU profiler, which tells
	// a failure where the process ran.
	var profiles []string
	for n := 1; ; n++ {
		runtime.GC()
		var prof *os.File
		if n > 1 {
			var err error
			if prof, err = os.Create(filepath.Join(t.TempDir(), "cpu.pprof")); err != nil {
				t.Fatal(err)
			}
			// A sample each millisecond: at the 100 a second of
			// StartCPUProfile, the few tens of milliseconds to explain
			// would give a handful. StartCPUProfile warns that it keeps
			// this rate.
			runtime.SetCPUProfileRate(1000)
			if err := pprof.StartCPUProfile(prof); err != nil {
				t.Fatal(err)
			}
		}
		mu.Lock()
		counting, steps = true, nil
		mu.Unlock()
		rt := readIdle(t)
		used, start := cpuTime(t), time.Now()
		time.Sleep(time.Second)
		used, wall := cpuTime(t)-used, time.Since(start)
		split := rt.during(readIdle(t))
		if prof != nil {
			pprof.StopCPUProfile()
			if err := prof.Close(); err != nil {
				t.Fatal(err)
			}
			profiles = append(profiles, prof.Name())
		}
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
		t.Logf("%v of CPU in %v. The process: %s. The Consume: %s", used, wall, split, strings.Join(what, ", "))
		if used <= wall/50 {
			break
		}
		msg := fmt.Sprintf("an idle Consume used %v of CPU in %v, want less than 2%%", used, wall)
		if looks < 0 || looks > 2 || ran > wall/50 || n == 3 {
			t.Fatal(msg + profileTop(t, profiles))
		}
		t.Logf("%s: the Consume only looked for messages, for %v in all, and the rest is other code of the process: measured again", msg, ran)
	}
	r.alive(t)
	publish(t, q, "after")
	if b := recv(t, handled, "a message is handled after"); b != "after" {
		t.Fatalf("handled %q", b)
	}
}

// idleRuntime is what the Go runtime and the system tell of the process
// apart from the Consume: the CPU of the process in user and system mode,
// how long its threads waited for a CPU, and the free memory of the heap the runtime holds and has not given back
// to the system. Its background scavenger gives that back, at up to 1% of
// GOMAXPROCS, with a call to the system for each piece.
type idleRuntime struct {
	user, sys time.Duration
	wait      time.Duration // the threads of the process waited for a CPU, -1 if not known
	free      int64         // free memory of the heap not given back, bytes
	released  int64         // memory of the heap given back, bytes
}

func readIdle(t *testing.T) idleRuntime {
	t.Helper()
	s := []metrics.Sample{{Name: "/memory/classes/heap/free:bytes"}, {Name: "/memory/classes/heap/released:bytes"}}
	metrics.Read(s)
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		t.Fatal(err)
	}
	wait, err := procstat.Wait()
	if err != nil {
		wait = -1
	}
	return idleRuntime{
		wait:     wait,
		user:     time.Duration(u.Utime.Nano()),
		sys:      time.Duration(u.Stime.Nano()),
		free:     int64(s[0].Value.Uint64()),
		released: int64(s[1].Value.Uint64()),
	}
}

// during says what changed from a to b.
func (a idleRuntime) during(b idleRuntime) string {
	wait := "not known"
	if a.wait >= 0 && b.wait >= 0 {
		wait = (b.wait - a.wait).String()
	}
	return fmt.Sprintf("user %v, system %v, its threads waited for a CPU %s, free heap not given back %d KiB at the start and %d KiB at the end, heap given back %d KiB",
		b.user-a.user, b.sys-a.sys, wait, a.free>>10, b.free>>10, (b.released-a.released)>>10)
}

// profileTop gives the functions the CPU profiles at paths found running
// most, as go tool pprof lists them, for the message of a failure.
func profileTop(t *testing.T, paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Sprintf(". No CPU profile listed: %v", err)
	}
	gobin, err := exec.LookPath("go")
	if err != nil {
		return fmt.Sprintf(". The CPU profiles of the seconds measured again are %s, and no go command to list them: %v", strings.Join(paths, ", "), err)
	}
	cmd := exec.CommandContext(t.Context(), gobin, append([]string{"tool", "pprof", "-top", "-nodecount=30", exe}, paths...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Sprintf(". The CPU profiles of the seconds measured again are %s, go tool pprof failed: %v: %s", strings.Join(paths, ", "), err, out)
	}
	return fmt.Sprintf(". Where the process ran in the seconds measured again (go tool pprof -top):\n%s", out)
}
