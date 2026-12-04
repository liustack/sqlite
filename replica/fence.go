// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replica

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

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
	f, ok, err := replhook.OpenLease(r.name, true)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("replica: %s could not be made", replhook.LeaseFileName(r.name))
	}
	t := defaultLeaseTiming
	if r.opt.leaseTiming != nil {
		t = *r.opt.leaseTiming
	}
	l := newLease(client, path, r.store.URL, r.name, f, t, r.events)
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
	for txid := first; txid <= r.c.Durable(); txid++ {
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
	r.over, r.restored, r.resized, r.dropFill, r.at, r.fenceTXID = post, nil, nil, false, nil, 0
	defer func() { r.over = 0 }()
	return r.open(ctx, lk)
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
