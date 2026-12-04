// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package csqlite

// commitGates holds the gates of SetCommitGate by handle.
var commitGates table[func() bool]

// NewCommitGate is a gate that connections can be given (SetCommitGate):
// refuse says a transaction may not commit now. It must return soon, and
// must not use the connection. A gate is kept for as long as the process
// runs.
func NewCommitGate(refuse func() bool) uintptr { return commitGates.add(&refuse) }

// SetCommitGate makes each transaction of the connection commit only while
// the gate h (NewCommitGate) does not refuse: a refused COMMIT, also the
// one at the end of a statement in autocommit, fails with
// CONSTRAINT_COMMITHOOK, and SQLite rolls the transaction back. h 0 takes
// the gate away.
func (c *Conn) SetCommitGate(h uintptr) error {
	return c.err(int(int32(go_commit_gate(c.sp, c.db, h))))
}

// host_commit says whether a transaction may commit now, by the gate h: 0
// lets it. A gate that panics refuses.
func host_commit(sp, h uintptr) (ret uintptr) {
	defer failWith(sp, &ret, 1)
	if (*commitGates.get(h))() {
		return 1
	}
	return 0
}
