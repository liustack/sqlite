// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// xan reads the traces of xproc (server.trace, cmd.trace) and says where the
// time of the command's waits and of the server went. Measurement only.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"
)

type ev struct {
	t    int64
	k    byte
	a, b int64
}

func read(path string) []ev {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []ev
	s := bufio.NewScanner(f)
	for s.Scan() {
		var e ev
		var k string
		if _, err := fmt.Sscanf(s.Text(), "%d %s %d %d", &e.t, &k, &e.a, &e.b); err != nil {
			panic(err)
		}
		e.k = k[0]
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].t < out[j].t })
	return out
}

const (
	shmUnlock = 1
	shmLock   = 2
	shmExcl   = 8
)

type span struct{ from, to int64 }

// proc is what one process did.
type proc struct {
	write   []span // held SQLite's write lock (slot 0)
	ckpt    []span // the driver's checkpoints
	ckptOK  []bool // the checkpoint copied all it saw (nlog == nckpt)
	ckptLog []int64 // the frames the checkpoint saw
	ckpt2   []bool  // the checkpoint ran again at once (fix)
	busy    []span // busy waits
	poll    []bool // the busy wait was a short poll (A0)
	walSync []span
	walSize []int64
	dbSync  []span
	rows    []int64 // times of the rows written (server)
	fails   []int64 // times of refused write locks
	tries   []int64 // times of write lock attempts
	frames  []ev    // F events: frames after a commit
}

func build(evs []ev) *proc {
	p := &proc{}
	var wfrom, cfrom, bfrom, sfrom int64 = -1, -1, -1, -1
	var sk, ssize int64
	poll := false
	again := false
	for _, e := range evs {
		switch e.k {
		case 'L':
			off, fl := e.a&0xff, e.a>>8
			if off != 0 {
				continue
			}
			switch {
			case fl&shmUnlock != 0:
				if wfrom >= 0 {
					p.write = append(p.write, span{wfrom, e.t})
					wfrom = -1
				}
			case fl&shmLock != 0 && fl&shmExcl != 0:
				p.tries = append(p.tries, e.t)
				if e.b == 0 {
					wfrom = e.t
				} else {
					p.fails = append(p.fails, e.t)
				}
			}
		case 'C':
			cfrom = e.t
			again = e.b == 1
		case 'c':
			if cfrom >= 0 {
				p.ckpt = append(p.ckpt, span{cfrom, e.t})
				p.ckptOK = append(p.ckptOK, e.a >= 0 && e.a == e.b)
				p.ckptLog = append(p.ckptLog, e.a)
				p.ckpt2 = append(p.ckpt2, again)
				cfrom = -1
			}
		case 'B':
			bfrom = e.t
			poll = false
		case 'P':
			poll = true
		case 'b':
			if bfrom >= 0 {
				p.busy = append(p.busy, span{bfrom, e.t})
				p.poll = append(p.poll, poll)
				bfrom = -1
			}
		case 'S':
			sfrom, sk, ssize = e.t, e.a, e.b
		case 's':
			if sfrom >= 0 {
				if sk == 1 {
					p.walSync = append(p.walSync, span{sfrom, e.t})
					p.walSize = append(p.walSize, ssize)
				} else if sk == 0 {
					p.dbSync = append(p.dbSync, span{sfrom, e.t})
				}
				sfrom = -1
			}
		case 'R':
			p.rows = append(p.rows, e.t)
		case 'F':
			p.frames = append(p.frames, e)
		}
	}
	return p
}

// in says whether t is inside one of spans (sorted by from), and which.
func in(spans []span, t int64) int {
	i := sort.Search(len(spans), func(i int) bool { return spans[i].from > t }) - 1
	if i >= 0 && t <= spans[i].to {
		return i
	}
	return -1
}

// overlap is the time of spans inside [from, to].
func overlap(spans []span, from, to int64) int64 {
	var sum int64
	for _, s := range spans {
		if s.to < from || s.from > to {
			continue
		}
		sum += min(s.to, to) - max(s.from, from)
	}
	return sum
}

func count(ts []int64, from, to int64) int {
	return sort.Search(len(ts), func(i int) bool { return ts[i] > to }) - sort.Search(len(ts), func(i int) bool { return ts[i] >= from })
}

func ms(d int64) string { return fmt.Sprintf("%.2fms", float64(d)/1e6) }

func pct(v []int64, p float64) int64 {
	if len(v) == 0 {
		return 0
	}
	v = slices.Clone(v)
	slices.Sort(v)
	return v[min(len(v)-1, int(float64(len(v))*p))]
}

func main() {
	verbose := flag.Int("v", 0, "print the timeline of the command's n longest waits")
	flag.Parse()
	dir := flag.Arg(0)
	sev := read(filepath.Join(dir, "server.trace"))
	cev := read(filepath.Join(dir, "cmd.trace"))
	s := build(sev)
	c := build(cev)
	start := sev[0].t

	// The command's transactions.
	type tx struct {
		begin, got, end, commitEnd int64
		failed                     bool
	}
	var txs []tx
	var cur tx
	for _, e := range cev {
		switch e.k {
		case 'X':
			cur = tx{begin: e.t}
		case 'x':
			cur.got = e.t
		case 'y':
			cur.commitEnd = e.t
			txs = append(txs, cur)
		}
	}
	if len(txs) == 0 {
		fmt.Println("server alone")
	}

	// Q1: the waits of the command.
	if len(txs) > 0 {
		var waits []int64
		cls := map[string]int{}
		var clsWait = map[string][]int64{}
		for _, t := range txs {
			w := t.got - t.begin
			waits = append(waits, w)
			// The write lock the command took in this BEGIN: the last
			// success before got.
			var at int64 = -1
			for _, sp := range c.write {
				if sp.from >= t.begin && sp.from <= t.got {
					at = sp.from
				}
			}
			kind := "no BUSY"
			if count(c.fails, t.begin, t.got) > 0 {
				switch {
				case at < 0:
					kind = "?"
				case in(s.ckpt, at) >= 0:
					kind = "BUSY, in at a server checkpoint"
				default:
					kind = "BUSY, in between server commits"
				}
			} else if at >= 0 && in(s.ckpt, at) >= 0 {
				kind = "no BUSY, at a server checkpoint"
			}
			cls[kind]++
			clsWait[kind] = append(clsWait[kind], w)
		}
		fmt.Printf("command: %d transactions, wait p50 %s p90 %s max %s\n", len(txs), ms(pct(waits, .5)), ms(pct(waits, .9)), ms(pct(waits, 1)))
		for k, n := range cls {
			fmt.Printf("  %-36s %3d  wait p50 %s max %s\n", k, n, ms(pct(clsWait[k], .5)), ms(pct(clsWait[k], 1)))
		}
		// Over all the waits: what the server did meanwhile.
		var wsum, held, ckpt, free, tries, fails, gaps, stale int64
		var gapLens []int64
		for _, t := range txs {
			if count(c.fails, t.begin, t.got) == 0 {
				continue
			}
			wsum += t.got - t.begin
			held += overlap(s.write, t.begin, t.got)
			ckpt += overlap(s.ckpt, t.begin, t.got)
			tries += int64(count(c.tries, t.begin, t.got))
			fails += int64(count(c.fails, t.begin, t.got))
			for _, sp := range c.write {
				if sp.from >= t.begin && sp.to < t.got {
					stale++
				}
			}
			// the gaps between server commits inside the wait
			for i := 1; i < len(s.write); i++ {
				g := span{s.write[i-1].to, s.write[i].from}
				if g.from >= t.begin && g.to <= t.got {
					gaps++
					gapLens = append(gapLens, g.to-g.from)
					free += g.to - g.from
				}
			}
		}
		if wsum > 0 {
			fmt.Printf("  waits with BUSY: %s in all, server held the write lock %.0f%%, was in a checkpoint %.0f%%, between commits %.0f%% (%d gaps, p50 %s p90 %s max %s)\n",
				ms(wsum), 100*float64(held)/float64(wsum), 100*float64(ckpt)/float64(wsum), 100*float64(free)/float64(wsum), gaps, ms(pct(gapLens, .5)), ms(pct(gapLens, .9)), ms(pct(gapLens, 1)))
			fmt.Printf("  command tries %d, refused %d, got it on an old snapshot and let go %d, one try each %s of waiting\n", tries, fails, stale, ms(wsum/max(tries, 1)))
		}
		var polls, long int
		for i := range c.busy {
			if c.poll[i] {
				polls++
			}
			if c.busy[i].to-c.busy[i].from > 2e6 {
				long++
			}
		}
		fmt.Printf("  command busy waits %d (short polls %d, longer than 2ms %d)\n", len(c.busy), polls, long)
		if *verbose > 0 {
			idx := make([]int, len(txs))
			for i := range idx {
				idx[i] = i
			}
			sort.Slice(idx, func(a, b int) bool { return txs[idx[a]].got-txs[idx[a]].begin > txs[idx[b]].got-txs[idx[b]].begin })
			for _, i := range idx[:min(*verbose, len(idx))] {
				t := txs[i]
				fmt.Printf("  -- tx %d at %s waited %s\n", i, ms(t.begin-start), ms(t.got-t.begin))
				timeline(s, c, t.begin-2e6, t.got+1e6, start)
			}
		}
	}

	// Q2: the server over the window of the command (or 1 s to 1 s + 2.2 s alone).
	from, to := start+int64(time.Second), start+int64(3200*time.Millisecond)
	if len(txs) > 0 {
		from, to = txs[0].begin, txs[len(txs)-1].commitEnd
		if n := len(s.rows); n > 0 {
			to = min(to, s.rows[n-1])
		}
	}
	w := to - from
	rows := count(s.rows, from, to)
	cHeld := overlap(c.write, from, to)
	sHeld := overlap(s.write, from, to)
	sCkpt := overlap(s.ckpt, from, to)
	cCkpt := overlap(c.ckpt, from, to)
	sBusy := overlap(s.busy, from, to)
	commits := 0
	for _, sp := range s.write {
		if sp.from >= from && sp.to <= to {
			commits++
		}
	}
	// after each command commit, how long until the server has the lock
	var hand []int64
	for _, sp := range c.write {
		if sp.to < from || sp.to > to {
			continue
		}
		next := int64(-1)
		if i := sort.Search(len(s.write), func(i int) bool { return s.write[i].from >= sp.to }); i < len(s.write) {
			next = s.write[i].from
		}
		if i := sort.Search(len(c.write), func(i int) bool { return c.write[i].from >= sp.to }); i < len(c.write) && (next < 0 || c.write[i].from < next) {
			next = c.write[i].from
		}
		if next >= 0 {
			hand = append(hand, next-sp.to)
		}
	}
	var handSum int64
	for _, h := range hand {
		handSum += h
	}
	// WAL syncs of the server in the window, growing the file or not
	var maxSize int64
	var grow, same []int64
	for i, sp := range s.walSync {
		if sp.from < from {
			maxSize = max(maxSize, s.walSize[i])
			continue
		}
		if sp.from > to {
			break
		}
		d := sp.to - sp.from
		if s.walSize[i] > maxSize {
			grow = append(grow, d)
			maxSize = s.walSize[i]
		} else {
			same = append(same, d)
		}
	}
	var growSum, sameSum int64
	for _, d := range grow {
		growSum += d
	}
	for _, d := range same {
		sameSum += d
	}
	dbs := overlap(s.dbSync, from, to)
	ck, ckOK, ck2 := 0, 0, 0
	for i, sp := range s.ckpt {
		if sp.from >= from && sp.from <= to {
			ck++
			if s.ckpt2[i] {
				ck2++
			}
			if s.ckptOK[i] {
				ckOK++
			}
		}
	}
	var maxFrames, restarts int64
	var last int64 = -1
	for _, e := range s.frames {
		if e.t < from || e.t > to {
			continue
		}
		maxFrames = max(maxFrames, e.a)
		if last >= 0 && e.a < last {
			restarts++
		}
		last = e.a
	}
	pf := func(d int64) string { return fmt.Sprintf("%5.1f%%", 100*float64(d)/float64(w)) }
	fmt.Printf("server over %s: %d rows (%.0f/s) in %d commits\n", ms(w), rows, float64(rows)/(float64(w)/1e9), commits)
	fmt.Printf("  command holds the write lock  %s %s (%d commits)\n", pf(cHeld), ms(cHeld), count(func() []int64 {
		var v []int64
		for _, sp := range c.write {
			v = append(v, sp.from)
		}
		return v
	}(), from, to))
	fmt.Printf("  server holds the write lock   %s %s, of which WAL syncs %s (%d growing the WAL, mean %s, %d not, mean %s)\n", pf(sHeld), ms(sHeld), pf(growSum+sameSum), len(grow), ms(growSum/max(int64(len(grow)), 1)), len(same), ms(sameSum/max(int64(len(same)), 1)))
	fmt.Printf("  server checkpoints            %s %s (%d, %d of them again at once, %d copied all, db syncs %s)\n", pf(sCkpt), ms(sCkpt), ck, ck2, ckOK, ms(dbs))
	fmt.Printf("  command checkpoints           %s %s (%d)\n", pf(cCkpt), ms(cCkpt), len(c.ckpt))
	fmt.Printf("  server busy waits             %s %s (%d, short polls %d)\n", pf(sBusy), ms(sBusy), len(s.busy), func() int {
		n := 0
		for _, p := range s.poll {
			if p {
				n++
			}
		}
		return n
	}())
	fmt.Printf("  free after a command commit   %s %s (p50 %s max %s)\n", pf(handSum), ms(handSum), ms(pct(hand, .5)), ms(pct(hand, 1)))
	fmt.Println("  " + ckptReport(s, c, from, to))
	fmt.Printf("  WAL at most %d frames, started over %d times; rows per ms of server lock %.1f\n", maxFrames, restarts, float64(rows)/(float64(sHeld)/1e6))
}

// timeline prints what both did between from and to.
func timeline(s, c *proc, from, to, start int64) {
	type line struct {
		t   int64
		txt string
	}
	var out []line
	add := func(who string, p *proc) {
		for _, sp := range p.write {
			if sp.to >= from && sp.from <= to {
				out = append(out, line{sp.from, fmt.Sprintf("%s write lock %s", who, ms(sp.to-sp.from))})
			}
		}
		for i, sp := range p.ckpt {
			if sp.to >= from && sp.from <= to {
				out = append(out, line{sp.from, fmt.Sprintf("%s checkpoint %s all=%v", who, ms(sp.to-sp.from), p.ckptOK[i])})
			}
		}
		for i, sp := range p.busy {
			if sp.to >= from && sp.from <= to && who == "cmd" {
				out = append(out, line{sp.from, fmt.Sprintf("%s busy %s poll=%v", who, ms(sp.to-sp.from), p.poll[i])})
			}
		}
		for _, t := range p.fails {
			if t >= from && t <= to && who == "srv" {
				out = append(out, line{t, fmt.Sprintf("%s refused", who)})
			}
		}
	}
	add("srv", s)
	add("cmd", c)
	sort.Slice(out, func(i, j int) bool { return out[i].t < out[j].t })
	for _, l := range out {
		fmt.Printf("     %9.3fms %s\n", float64(l.t-start)/1e6, l.txt)
	}
}

// ckptReport says, for each server checkpoint from..to, whether the command
// committed inside it, took the lock inside it and committed after, or
// neither, and whether the server's WAL started over after it.
func ckptReport(s, c *proc, from, to int64) string {
	var inside, across, none, restartInside, restartAcross, restartNone int
	for i, ck := range s.ckpt {
		if ck.from < from || ck.from > to {
			continue
		}
		kind := 0
		for _, w := range c.write {
			if w.from >= ck.from && w.from <= ck.to {
				if w.to <= ck.to {
					kind = 1
				} else {
					kind = 2
				}
			}
		}
		// The WAL started over: the first F of the server after the
		// checkpoint has a new salt or fewer frames than the checkpoint saw.
		restarted := false
		for _, e := range s.frames {
			if e.t > ck.to {
				restarted = e.a < s.ckptLog[i]
				break
			}
		}
		switch kind {
		case 1:
			inside++
			if restarted {
				restartInside++
			}
		case 2:
			across++
			if restarted {
				restartAcross++
			}
		default:
			none++
			if restarted {
				restartNone++
			}
		}
	}
	return fmt.Sprintf("checkpoints: command committed inside %d (WAL started over after %d), took the lock inside and committed after %d (%d), neither %d (%d)",
		inside, restartInside, across, restartAcross, none, restartNone)
}
