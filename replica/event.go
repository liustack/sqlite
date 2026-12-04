// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replica

import (
	"log/slog"
	"time"
)

// OnEvent gets what replication does on its own and the errors of its work
// in the background, as they happen. It is called with no lock of the
// replica held, from Start, db.Close or a goroutine of the replica, and
// should return soon: it must not call db.Close, nor wait for a write to
// the database. Without it, nothing is reported: Status says the same at
// any time. Nothing is ever printed.
//
//	replica.OnEvent(func(e replica.Event) { slog.Info("replica", "event", e) })
func OnEvent(f func(Event)) Option { return func(o *options) { o.onEvent = f } }

// An Event is something replication did, or failed to do, on its own.
type Event struct {
	Kind  EventKind
	Path  string // the database
	Time  time.Time
	Err   error // for the kinds that fail, and why a full copy was staged
	Point Point // for EventRestored and EventFullCopy
}

// LogValue gives the event to log/slog as a group: kind and path, and
// txid and err when the event has them.
func (e Event) LogValue() slog.Value {
	attrs := []slog.Attr{slog.String("kind", e.Kind.String()), slog.String("path", e.Path)}
	if e.Point.TXID > 0 {
		attrs = append(attrs, slog.Uint64("txid", e.Point.TXID))
	}
	if e.Err != nil {
		attrs = append(attrs, slog.String("err", e.Err.Error()))
	}
	return slog.GroupValue(attrs...)
}

// An EventKind says what an Event is.
type EventKind int

const (
	EventRestored       EventKind = iota // Start restored the latest state into the database
	EventFullCopy                        // a full copy was staged: Err says why
	EventUploadFailed                    // the work in the background failed and is tried again: the first failure, then once a minute at most
	EventUploadsResumed                  // uploads go through again
	EventStagingFull                     // staging stopped at StagingLimit
	EventConflict                        // another replicator wrote to the replica: uploads stopped
	EventTookOver                        // this process took over from another of this machine
	EventTakeoverFailed                  // this process could not take over from another of this machine, and tries again: the first failure, then once a minute at most
)

var eventNames = [...]string{"restored", "full-copy", "upload-failed", "uploads-resumed", "staging-full", "conflict",
	"took-over", "takeover-failed"}

func (k EventKind) String() string {
	if k >= 0 && int(k) < len(eventNames) {
		return eventNames[k]
	}
	return "unknown"
}

// Phase is what replication of a database does now.
type Phase int

const (
	PhaseStarting     Phase = iota // Start runs: checks, or restores
	PhaseWaitingLease              // Start waits for the lease another machine holds
	PhaseReplicating               // this process uploads
	PhaseFollowing                 // another process of this machine uploads (State.Replicator)
	PhaseStopped                   // uploads stopped for good (ErrConflict): State.Err says why
	PhaseClosed                    // db.Close ended it
)

var phaseNames = [...]string{"starting", "waiting-lease", "replicating", "following", "stopped", "closed"}

func (p Phase) String() string {
	if p >= 0 && int(p) < len(phaseNames) {
		return phaseNames[p]
	}
	return "unknown"
}

// LeaseStatus is how the lease of the replica stands. Without Lease it is
// nil.
type LeaseStatus struct {
	Holder     string // host:pid, this process when it holds it
	Generation int64
	Renewed    time.Duration // since the last renewal this machine saw
	Refusing   bool          // writes are refused (ErrLeaseLost)
}
