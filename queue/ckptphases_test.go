// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/liustack/sqlite/internal/vfs"
)

// A ckpt is one checkpoint as the VFS saw it: the sync of the WAL that
// begins it, the pages written to the database, and the sync of the
// database that ends it. Measurement only.
type ckpt struct {
	walSync    time.Duration // the last sync of the WAL before the first page
	walGap     time.Duration // from the end of that sync to the first page
	pages      int           // writes to the database
	copyWall   time.Duration // from the first page to the end of the last
	writeSum   time.Duration // the time of the writes themselves
	maxWrite   time.Duration // the longest write
	truncate   time.Duration // a truncate of the database, if any
	dbSync     time.Duration // the sync of the database
	total      time.Duration // from the start of the sync of the WAL to the end of the sync of the database
	start, end time.Time
}

// ckptRecorder puts together the operations SetTiming tells of into the
// checkpoints of the database db.
type ckptRecorder struct {
	db, wal string
	mu      sync.Mutex
	// The last sync of the WAL, and the checkpoint that has written pages
	// and not yet synced the database.
	walStart time.Time
	walD     time.Duration
	cur      *ckpt
	firstAt  time.Time
	lastEnd  time.Time
	done     []ckpt
	walSyncs int
}

func newCkptRecorder(db string) *ckptRecorder {
	r := &ckptRecorder{db: db, wal: db + "-wal"}
	vfs.SetTiming(r.op)
	return r
}

func (r *ckptRecorder) stop() []ckpt {
	vfs.SetTiming(nil)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.done
}

func (r *ckptRecorder) op(path string, op vfs.Op, start time.Time, d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case path == r.wal && op == vfs.OpSync:
		r.walStart, r.walD = start, d
		r.walSyncs++
	case path == r.db && op == vfs.OpWrite:
		if r.cur == nil {
			r.cur = &ckpt{start: start, walSync: -1}
			if !r.walStart.IsZero() && (len(r.done) == 0 || r.walStart.After(r.done[len(r.done)-1].end)) {
				r.cur.walSync = r.walD
				r.cur.walGap = start.Sub(r.walStart.Add(r.walD))
				r.cur.start = r.walStart
			}
			r.firstAt = start
		}
		r.cur.pages++
		r.cur.writeSum += d
		r.cur.maxWrite = max(r.cur.maxWrite, d)
		r.lastEnd = start.Add(d)
	case path == r.db && op == vfs.OpTruncate:
		if r.cur != nil {
			r.cur.truncate += d
		}
	case path == r.db && op == vfs.OpSync:
		if r.cur == nil {
			return // a checkpoint that copied nothing
		}
		c := *r.cur
		r.cur = nil
		c.copyWall = r.lastEnd.Sub(r.firstAt)
		c.dbSync = d
		c.end = start.Add(d)
		c.total = c.end.Sub(c.start)
		r.done = append(r.done, c)
	}
}

// ckptReport is a line for each checkpoint and the medians and the longest
// of each phase.
func ckptReport(cs []ckpt) string {
	var b strings.Builder
	var walSync, copyWall, writeSum, dbSync, total, perPage timings
	pages := 0
	for i, c := range cs {
		fmt.Fprintf(&b, "  checkpoint %d: %d pages, total %v: WAL sync %v, gap %v, copy %v (writes %v, longest %v), truncate %v, db sync %v\n",
			i, c.pages, c.total, c.walSync, c.walGap, c.copyWall, c.writeSum, c.maxWrite, c.truncate, c.dbSync)
		if c.walSync >= 0 {
			walSync = append(walSync, c.walSync)
		}
		copyWall = append(copyWall, c.copyWall)
		writeSum = append(writeSum, c.writeSum)
		dbSync = append(dbSync, c.dbSync)
		total = append(total, c.total)
		perPage = append(perPage, c.writeSum/time.Duration(max(c.pages, 1)))
		pages += c.pages
	}
	if len(cs) == 0 {
		return "  no checkpoint\n"
	}
	q := func(d timings) string {
		if len(d) == 0 {
			return "none"
		}
		return fmt.Sprintf("%v median, %v at most", d.at(0.5), d.at(1))
	}
	fmt.Fprintf(&b, "  %d checkpoints, %d pages: total %s. WAL sync %s. Copy %s. Writes %s, per page %s. DB sync %s\n",
		len(cs), pages, q(total), q(walSync), q(copyWall), q(writeSum), q(perPage), q(dbSync))
	return b.String()
}
