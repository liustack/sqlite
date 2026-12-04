// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replica

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/superfly/ltx"

	"github.com/liustack/sqlite/internal/replhook"
	"github.com/liustack/sqlite/replica/internal/capture"
	"github.com/liustack/sqlite/replica/internal/s3"
)

// Under a lease, a replicator takes over only once it took the next TXID of
// the replica: before Start returns, it uploads a file as that TXID, with
// If-None-Match as every upload. Then any other machine's upload of that
// TXID or one before it is refused: a holder that was frozen past the end
// of its lease and wakes up meets the TXID taken at its next upload, and
// stops (conflicted).

// takeLease takes the lease of the replica at path for r, waiting while
// another machine holds it (Start, or a takeover, waits). Status shows the
// wait on n.
func (r *replicator) takeLease(ctx context.Context, n *node, client *s3.Client, path string) error {
	gate := replhook.NewGate(r.name)
	t := defaultLeaseTiming
	if r.opt.leaseTiming != nil {
		t = *r.opt.leaseTiming
	}
	l := newLease(client, path, r.store.URL, r.name, gate, t, r.events)
	l.lost, l.freeze = r.leaseLost, r.opt.leaseFreeze
	n.mu.Lock()
	n.leasing = l
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		n.leasing = nil
		n.mu.Unlock()
	}()
	if err := l.acquire(ctx, func() {}); err != nil {
		return err
	}
	r.lease = l
	fences, err := listFences(ctx, client, path)
	if err != nil {
		l.end(ctx, ctx.Err() == nil)
		r.lease = nil
		return err
	}
	r.fences = fences
	return nil
}

// leaseLost stops the work on the replica for good, once the lease is lost
// for good (err, under ErrConflict): Status.Err says why.
func (r *replicator) leaseLost(err error) {
	r.setStatus(func(s *State) {
		if !errors.Is(s.Err, ErrConflict) {
			s.Err = err
		}
	})
	// Before it is ready, the start writes the state file itself, and its
	// fields are its own.
	if r.running.Load() {
		r.saveState()
	}
}

// conflicted ends the uploads for good with err, under ErrConflict: another
// replicator wrote to the replica. Under a lease, writes stop for good too,
// and the lease goes.
func (r *replicator) conflicted(err error) {
	r.setStatus(func(s *State) { s.Err = err })
	if r.lease != nil {
		r.lease.lose(err, true)
	}
}

// A fenceTakenError is the error of fence when another machine took the
// next TXID of the replica first.
type fenceTakenError struct {
	txid ltx.TXID
	key  string
}

func (e *fenceTakenError) Error() string {
	return fmt.Sprintf("replica: %s, TXID %s, was taken by another machine as this one took the lease", e.key, e.txid)
}

// fenceOrCatchUp takes the next TXID of the replica (fence). When another
// machine took it first, the database is brought to the replica's new end
// and the next TXID taken again, as long as the database holds no write
// the replica does not have: else it fails with ErrDiverged, and nothing
// is written over. lk is the lock of the staging, which goes with a
// failure once r.c is nil.
func (r *replicator) fenceOrCatchUp(ctx context.Context, lk *capture.StagingLock) error {
	for {
		err := r.fence(ctx)
		var taken *fenceTakenError
		if !errors.As(err, &taken) {
			return err
		}
		// What is staged past the replica's end is the token alone, which
		// holds no write of the program.
		if r.fenceTXID != taken.txid || r.c.Durable() != taken.txid {
			return &DivergedError{Path: r.name, URL: r.store.URL, TXID: uint64(taken.txid)}
		}
		// Still the holder, before the copy.
		if err := r.lease.renew(ctx, nil); err != nil {
			return err
		}
		if err := r.catchUp(ctx, lk); err != nil {
			return err
		}
	}
}

// fence uploads the staged files not uploaded, the first of which takes
// the next TXID of the replica: a file that holds no write of the program
// (r.fenceTXID) when there are none. Another machine's file at the first
// is a *fenceTakenError, at a later one a conflict.
func (r *replicator) fence(ctx context.Context) error {
	if r.restored != nil && r.c.Durable() == r.uploaded()+1 {
		// The page 1 (or the copy of another page size) a restore staged.
		r.fenceTXID = r.uploaded() + 1
	}
	if r.c.Durable() <= r.uploaded() {
		txid, page1, err := r.c.Fence(ctx)
		if err != nil {
			return err
		}
		if page1 {
			r.fenceTXID = txid
		}
	}
	if r.opt.fenceHook != nil {
		r.opt.fenceHook()
	}
	select {
	case r.busy <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-r.busy }()
	first := r.uploaded() + 1
	// Each file goes only while the lease is held, with time left: once
	// another machine took it over, a file of this one at the next TXID
	// would take that TXID from it, and its writes there could never be
	// uploaded.
	if err := r.lease.hold(ctx); err != nil {
		return err
	}
	if err := r.markFence(ctx, first); err != nil {
		return err
	}
	for txid := first; txid <= r.c.Durable(); txid++ {
		if err := r.lease.hold(ctx); err != nil {
			return err
		}
		key, err := r.putLTX(ctx, 0, filepath.Join(r.c.Dir(), ltx.FormatFilename(txid, txid)))
		switch {
		case errors.Is(err, errTaken) && txid == first:
			return &fenceTakenError{txid: txid, key: key}
		case errors.Is(err, errTaken):
			err = fmt.Errorf("%w: %s has another file", ErrConflict, key)
			r.conflicted(err)
			return err
		case err != nil:
			return err
		}
	}
	return r.c.Done(r.uploaded())
}

// catchUp brings the database, which is where the staged files end (the
// token, holding no write of the program), to the end of the replica,
// which another machine moved on: it copies the replica's end over it, as
// into a new database, once it found the database still where it was, and
// opens the capturer again. lk is held, and goes with a failure.
func (r *replicator) catchUp(ctx context.Context, lk *capture.StagingLock) error {
	_, post := r.c.Base()
	// Held (Options.Hold): the staging stays locked, by lk. r.c stays the
	// closed capturer until the next one opened.
	if err := r.c.Close(); err != nil {
		lk.Unlock()
		return err
	}
	if err := r.readReplica(ctx); err != nil {
		lk.Unlock()
		return err
	}
	r.over, r.restored, r.resized, r.dropFill, r.fenceTXID = post, nil, nil, false, 0
	r.setAt(nil)
	defer func() { r.over = 0 }()
	if err := r.open(ctx, lk); err != nil {
		return err
	}
	// The capturer closed took the file out of sqlite.Stats.
	return replhook.SetStats(r.name, r.stats)
}

// leaseMismatch is the error of a process that follows, or takes over,
// whose Lease is not the one of the process pid that replicates the
// database name, which takes a lease when holderLeases: with one taking a
// lease and the other not, the lease would hold while one of them uploads
// and not while the other does.
func leaseMismatch(name string, pid int, holderLeases bool) error {
	if holderLeases {
		return fmt.Errorf("replica: %s is replicated by pid %d with Lease: call replica.Start with replica.Lease() in every process of the database", name, pid)
	}
	return fmt.Errorf("replica: %s is replicated by pid %d without Lease: call replica.Start with the same options in every process of the database", name, pid)
}

// The level 0 file that takes the next TXID at a takeover fences the old
// holder off only while it is there: an upload of the old holder held up
// in the network or in a frozen process, of that TXID, would be taken once
// it was deleted. The old holder uploads in TXID order and stops at its
// first refused upload, so that file is the one it can meet. So it is never
// deleted: before it is uploaded, a marker <path>/fence/<TXID> says so, and
// every holder under a lease reads the markers as it starts and keeps the
// level 0 files they name (remove). It costs one small object for each
// takeover, and no clock of any machine or of the store.

// fenceName is the marker of the fence at txid in the replica at path.
func fenceName(path string, txid ltx.TXID) string { return path + "/fence/" + txid.String() }

// markFence writes the marker of the fence at txid, before its file is
// uploaded.
func (r *replicator) markFence(ctx context.Context, txid ltx.TXID) error {
	if r.fences[txid] {
		return nil
	}
	if err := r.client.Put(ctx, fenceName(r.path, txid), bytes.NewReader(nil), 0, s3.PutOptions{}); err != nil {
		return err
	}
	if r.fences == nil {
		r.fences = map[ltx.TXID]bool{}
	}
	r.fences[txid] = true
	return nil
}

// listFences reads the markers of the fences of the replica at path.
func listFences(ctx context.Context, c *s3.Client, path string) (map[ltx.TXID]bool, error) {
	fences := map[ltx.TXID]bool{}
	for o, err := range c.List(ctx, path+"/fence/", "") {
		if err != nil {
			return nil, err
		}
		txid, err := ltx.ParseTXID(strings.TrimPrefix(o.Key, path+"/fence/"))
		if err != nil {
			continue
		}
		fences[txid] = true
	}
	return fences, nil
}

// fenced says f is the level 0 file of a fence, which stays (markFence).
func (r *replicator) fenced(f remoteFile) bool {
	return f.level == 0 && f.min == f.max && r.fences[f.max]
}

// leftOut is files without those left below the oldest snapshot with
// nothing that goes on from them: a level 0 file, at or before the end of
// the oldest snapshot, whose next TXID no file of levels 0 to 2 holds. Such
// a file can neither lead a restore past itself nor be a state a restore
// to its time should give, as the files after it, which retention deleted,
// changed the database since. The level 0 file of a fence is left so once
// retention let go of the files around it (fenced). With keep not nil,
// only the files keep says are left out.
func leftOut(files []remoteFile, keep func(remoteFile) bool) []remoteFile {
	var oldest ltx.TXID
	for _, f := range files {
		if f.level == snapshotLevel && (oldest == 0 || f.max < oldest) {
			oldest = f.max
		}
	}
	if oldest == 0 {
		return files
	}
	out := files[:0:0]
	for _, f := range files {
		if f.level == 0 && f.max < oldest && (keep == nil || keep(f)) && !slices.ContainsFunc(files, func(g remoteFile) bool {
			return g.level < snapshotLevel && g.min <= f.max+1 && f.max+1 <= g.max
		}) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// dropKept takes the level 0 files of fences that retention let go of the
// files around off r.files: they stay in the replica, and no work on the
// replica reads or deletes them again (leftOut).
func (r *replicator) dropKept() {
	r.files = leftOut(r.files, r.fenced)
}
