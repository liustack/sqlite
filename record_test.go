// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/liustack/sqlite/internal/procstat"
	"github.com/liustack/sqlite/internal/vfs"
)

// A record keeps what happened in a test whose bound is a time, so that a
// call past its bound says what it waited for: each event with when it
// began and ended, on the clock of this process.
type record struct {
	mu     sync.Mutex
	events []event
	runs   map[string]int // the last event of each run (addRun)
}

type event struct {
	from, to time.Time
	what     string
	// Of a run: how many it holds, the longest of them and the longest
	// time between two of them.
	n            int
	longest, gap time.Duration
	// io says it is a call on a file that took over 5ms (record.io).
	io bool
}

func (r *record) add(from, to time.Time, format string, args ...any) {
	r.mu.Lock()
	r.events = append(r.events, event{from: from, to: to, what: fmt.Sprintf(format, args...)})
	r.mu.Unlock()
}

// addRun adds an event of a run, such as the transactions of another
// process one after the other: one that begins within 1ms of the end of
// the last of the run joins it.
func (r *record) addRun(from, to time.Time, what string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runs == nil {
		r.runs = map[string]int{}
	}
	if i, ok := r.runs[what]; ok {
		if e := &r.events[i]; from.Sub(e.to) < time.Millisecond {
			e.n++
			e.gap = max(e.gap, from.Sub(e.to))
			e.longest = max(e.longest, to.Sub(from))
			e.to = to
			return
		}
	}
	r.runs[what] = len(r.events)
	r.events = append(r.events, event{from: from, to: to, what: what, n: 1, longest: to.Sub(from)})
}

// during gives the events that overlap from to to, in the order they
// began, each with its times from from.
func (r *record) during(from, to time.Time) string {
	r.mu.Lock()
	var in []event
	for _, e := range r.events {
		if e.to.After(from) && e.from.Before(to) {
			in = append(in, e)
		}
	}
	r.mu.Unlock()
	slices.SortFunc(in, func(a, b event) int { return a.from.Compare(b.from) })
	if len(in) == 0 {
		return "\tnothing"
	}
	var b strings.Builder
	for i, e := range in {
		if i > 0 {
			b.WriteByte('\n')
		}
		what := e.what
		if e.n == 1 {
			what = "one of the " + e.what
		} else if e.n > 1 {
			what = fmt.Sprintf("%d %s, one after the other: the longest %s, the longest time between two %s", e.n, e.what, ms(e.longest), ms(e.gap))
		}
		fmt.Fprintf(&b, "\t%s to %s (%s): %s", ms(e.from.Sub(from)), ms(e.to.Sub(from)), ms(e.to.Sub(e.from)), what)
	}
	return b.String()
}

// ioDuring is how much of the time from from to to a call on the files that
// took over 5ms (io), such as a sync, was under way: the time the disk kept
// the process waiting, each moment counted once however many calls ran then.
func (r *record) ioDuring(from, to time.Time) time.Duration {
	r.mu.Lock()
	var in []event
	for _, e := range r.events {
		if e.io && e.to.After(from) && e.from.Before(to) {
			in = append(in, e)
		}
	}
	r.mu.Unlock()
	slices.SortFunc(in, func(a, b event) int { return a.from.Compare(b.from) })
	var d time.Duration
	at := from // counted up to here
	for _, e := range in {
		if e.to.After(at) {
			end := e.to
			if end.After(to) {
				end = to
			}
			if e.from.After(at) {
				at = e.from
			}
			d += end.Sub(at)
			at = end
		}
	}
	return d
}

func ms(d time.Duration) string {
	return fmt.Sprintf("%.1fms", float64(d)/float64(time.Millisecond))
}

// beat records the times the goroutines of the process did not run: a
// heartbeat due each millisecond that comes more than 10ms late. With it
// go the CPU time the process used meanwhile, GOMAXPROCS, and how long its
// threads waited for a CPU (procstat) in a span that ends with the stall
// and holds it, read each 10ms or so, as on linux it reads a file for each
// thread. A stall in which the process used little CPU, or its threads
// waited for a CPU as long as the span, is one in which the system did not
// run the process. In one in which it ran, the Go runtime did not run the
// heartbeat: the collector stopped every goroutine, or a timer came late.
// It runs until t ends.
func (r *record) beat(t *testing.T) {
	step := clockStep()
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		read := func(f func() (time.Duration, error)) time.Duration {
			if d, err := f(); err == nil {
				return d
			}
			return -1
		}
		last, cpu := time.Now(), read(procstat.CPU)
		waitAt, wait := last, read(procstat.Wait)
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
			now, used := time.Now(), read(procstat.CPU)
			if now.Sub(last) > 10*time.Millisecond+step {
				span, procs := now.Sub(last.Add(step)), runtime.GOMAXPROCS(0)
				c, w, ran := "?", "?", "whether the system ran the process is not known"
				if used >= 0 && cpu >= 0 {
					c = ms(used - cpu)
					ran = "the process ran"
					if 10*(used-cpu) < span*time.Duration(procs) {
						ran = "the system did not run the process: it used under a tenth of the CPU it could"
					}
				}
				waited := read(procstat.Wait)
				if waited >= 0 && wait >= 0 {
					w = fmt.Sprintf("%s in the last %s", ms(waited-wait), ms(now.Sub(waitAt)))
					if waited-wait >= max(span, now.Sub(waitAt)) {
						ran = "the system did not run the process: its threads waited for a CPU as long as the stall"
					}
				}
				waitAt, wait = now, waited
				r.add(last.Add(step), now, "the heartbeat stalled, %s (it used %s of CPU on %d procs, its threads waited for a CPU %s)", ran, c, procs, w)
			} else if now.Sub(waitAt) >= 10*time.Millisecond {
				waitAt, wait = now, read(procstat.Wait)
			}
			last, cpu = now, used
		}
	}()
	t.Cleanup(func() {
		close(stop)
		<-stopped
	})
}

// clockStep is how far apart readings of the clock of Go are at least: a
// few nanoseconds on most systems, a tick of the system's timer (up to
// 15.625ms) on windows.
func clockStep() time.Duration {
	if runtime.GOOS == "windows" {
		return 15625 * time.Microsecond
	}
	return 0
}

// pauses records the pauses of the collector, which stop every goroutine:
// the last 256 of them, so it is called as the test ends.
func (r *record) pauses(since time.Time) {
	var s debug.GCStats
	s.PauseQuantiles = nil
	debug.ReadGCStats(&s)
	for i, end := range s.PauseEnd {
		if end.Before(since) {
			continue
		}
		r.add(end.Add(-s.Pause[i]), end, "the collector stopped the process")
	}
}

// io records each read, write, sync and truncate of a file in dir that took
// over 5ms, until t ends.
func (r *record) io(t *testing.T, dir string) {
	names := map[vfs.Op]string{vfs.OpRead: "read", vfs.OpWrite: "write", vfs.OpSync: "sync", vfs.OpTruncate: "truncate", vfs.OpClose: "close", vfs.OpDelete: "delete", vfs.OpShmUnmap: "unmap"}
	vfs.SetIOWatch(func(file string, op vfs.Op, start time.Time, took time.Duration) {
		if took > 5*time.Millisecond && strings.HasPrefix(file, dir) {
			r.mu.Lock()
			r.events = append(r.events, event{from: start, to: start.Add(took), what: fmt.Sprintf("%s of %s", names[op], filepath.Base(file)), io: true})
			r.mu.Unlock()
		}
	})
	t.Cleanup(func() { vfs.SetIOWatch(nil) })
}

// A busyRecord tells a record of the waits in the busy handler of the
// connections of a pool (recordBusy).
type busyRecord struct {
	rec   *record
	conns []*connWaits
}

// connWaits is the run of waits a connection is in: those that follow each
// other within 2ms are one, for one statement.
type connWaits struct {
	from, to time.Time
	n        int
	other    bool // its waits polled: another process held SQLite's lock
}

// recordBusy has the next n connections db gives tell rec of their waits in
// the busy handler, with what kept them out: another process, or a
// connection of this one. The writers of a test get them: the pool keeps
// them idle until then.
func recordBusy(t *testing.T, db *sql.DB, n int, rec *record) *busyRecord {
	t.Helper()
	b := &busyRecord{rec: rec}
	conns := make([]*sql.Conn, n)
	for i := range conns {
		sc, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		conns[i] = sc
		w := &connWaits{}
		b.conns = append(b.conns, w)
		sc.Raw(func(dc any) error {
			c := dc.(*conn)
			c.c.SetBusy(func(sleep time.Duration, late bool, interrupted <-chan struct{}) (bool, bool) {
				start := time.Now()
				again, polled := c.busyWait(sleep, late, interrupted)
				w.note(rec, start, time.Now(), polled)
				return again, polled
			}, c.noteLock)
			return nil
		})
	}
	for _, sc := range conns {
		sc.Close()
	}
	return b
}

// note adds a wait from from to to, which polled or not, to the run of w,
// or starts a new run, and tells rec of the run that ended.
func (w *connWaits) note(rec *record, from, to time.Time, polled bool) {
	if w.n > 0 && polled == w.other && from.Sub(w.to) < 2*time.Millisecond {
		w.to, w.n = to, w.n+1
		return
	}
	w.flush(rec)
	w.from, w.to, w.n, w.other = from, to, 1, polled
}

func (w *connWaits) flush(rec *record) {
	if w.n == 0 {
		return
	}
	if w.other {
		rec.add(w.from, w.to, "a connection of this process holding its write lock was kept out by another process, %d waits", w.n)
	} else {
		rec.add(w.from, w.to, "a connection of this process waited in the busy handler for one of this process, %d waits", w.n)
	}
	w.n = 0
}

// end tells the record of the runs still open, once the connections run
// no more statements.
func (b *busyRecord) end() {
	for _, w := range b.conns {
		w.flush(b.rec)
	}
}
