// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replica

import (
	"errors"
	"testing"

	"github.com/superfly/ltx"

	"github.com/liustack/sqlite/replica/internal/capture"
)

// What Start does with each database, staging folder and replica it finds.
func TestStartFrom(t *testing.T) {
	const a, b, c, x = ltx.ChecksumFlag | 1, ltx.ChecksumFlag | 2, ltx.ChecksumFlag | 3, ltx.ChecksumFlag | 9
	chain := []capture.StagedFile{{Min: 3, TXID: 3, Pre: a, Post: b}, {Min: 4, TXID: 4, Pre: b, Post: c}}
	from1 := []capture.StagedFile{{Min: 1, TXID: 1, Post: a}, {Min: 2, TXID: 2, Pre: a, Post: b}}
	uploaded := []capture.StagedFile{{Min: 4, TXID: 4, Pre: b, Post: c}}
	restored := []capture.StagedFile{{Min: 1, TXID: 3, Post: b}}
	end := func(txid ltx.TXID, post ltx.Checksum) remoteEnd { return remoteEnd{txid: txid, post: post} }
	mark := &capture.Mark{Restored: 3, End: 4, Post: c}
	filled := &capture.FillMark{TXID: 4, Post: c, Page1: []byte{1}}
	for _, tc := range []struct {
		name    string
		end     remoteEnd
		staged  []capture.StagedFile
		empty   bool
		mark    *capture.Mark
		filled  *capture.FillMark
		replace bool
		want    decision
		err     bool
	}{
		// A database that holds nothing.
		{"empty, empty replica, nothing staged", remoteEnd{}, nil, true, nil, nil, false, resume, false},
		{"empty, replica, nothing staged", end(4, c), nil, true, nil, nil, false, fill, false},
		{"empty, replica, the last uploaded staged", end(4, c), uploaded, true, nil, nil, false, fill, false},
		{"empty, replica, staged going on from it", end(2, a), chain, true, nil, nil, false, fill, false},
		{"empty, empty replica, staged from 1", remoteEnd{}, from1, true, nil, nil, false, fill, false},
		{"empty, replica, staged not going on from it", end(2, x), chain, true, nil, nil, false, 0, true},
		{"empty, replica after what is staged", end(5, x), chain, true, nil, nil, false, fill, false},
		{"empty, empty replica, staged for another", remoteEnd{}, chain, true, nil, nil, false, 0, true},
		{"empty, replica, staged not going on from it, Replace", end(2, x), chain, true, nil, nil, true, 0, true},
		{"empty, a mark: it counts for a database only", end(4, c), nil, true, nil, nil, false, fill, false},
		// A database that holds data.
		{"empty replica, nothing staged", remoteEnd{}, nil, false, nil, nil, false, resume, false},
		{"empty replica, staged from 1", remoteEnd{}, from1, false, nil, nil, false, resume, false},
		{"empty replica, staged for another", remoteEnd{}, chain, false, nil, nil, false, first, false},
		{"empty replica, a restore of another", remoteEnd{}, restored, false, nil, nil, false, first, false},
		{"replica at the last staged", end(4, c), chain, false, nil, nil, false, resume, false},
		{"replica inside the staged", end(3, b), chain, false, nil, nil, false, resume, false},
		{"replica just before the staged", end(2, a), chain, false, nil, nil, false, resume, false},
		{"replica at a restore", end(3, b), restored, false, nil, nil, false, resume, false},
		{"replica after the staged", end(5, x), chain, false, nil, nil, false, at, false},
		{"replica after the staged, Replace", end(5, x), chain, false, nil, nil, true, atOrNext, false},
		{"replica before the staged, a gap", end(1, x), chain, false, nil, nil, false, 0, true},
		{"same TXID, another checksum", end(4, x), chain, false, nil, nil, false, at, false},
		{"next TXID, another checksum", end(2, x), chain, false, nil, nil, false, 0, true},
		{"nothing staged", end(4, c), nil, false, nil, nil, false, at, false},
		{"apart, Replace", end(2, x), chain, false, nil, nil, true, next, false},
		{"nothing staged, Replace", end(4, c), nil, false, nil, nil, true, atOrNext, false},
		{"on, with Replace", end(4, c), chain, false, nil, nil, true, resume, false},
		// After a restore to an earlier state.
		{"a mark, the replica where it was", end(4, c), restored, false, mark, nil, false, next, false},
		{"a mark, the replica moved on", end(5, x), restored, false, mark, nil, false, 0, true},
		{"a mark, the replica moved on, Replace", end(5, x), restored, false, mark, nil, true, next, false},
		// After a copy into the database that did not get to its end.
		{"a copy, the replica where it was", end(4, c), nil, false, nil, filled, false, filledAt, false},
		{"a copy, the replica where it was, Replace", end(4, c), nil, false, nil, filled, true, filledAt, false},
		{"a copy, the replica moved on", end(5, x), nil, false, nil, filled, false, at, false},
	} {
		got, err := decide(tc.end, capture.State{Staged: tc.staged, Empty: tc.empty, Tables: !tc.empty}, tc.mark, tc.filled, tc.replace)
		if (err != nil) != tc.err || err != nil && !errors.Is(err, errApart) || err == nil && got != tc.want {
			t.Errorf("%s: %v %v, want %v (error %t)", tc.name, got, err, tc.want, tc.err)
		}
	}
	// Replace of a replica that holds a database by one with no table.
	big := remoteEnd{txid: 4, post: c, pages: 3}
	if _, err := decide(big, capture.State{}, nil, nil, true); !errors.Is(err, errReplaceEmpty) {
		t.Errorf("Replace with no table: %v", err)
	}
	if _, err := decide(big, capture.State{Tables: true}, nil, nil, true); err != nil {
		t.Errorf("Replace with a table: %v", err)
	}
	if _, err := decide(big, capture.State{}, nil, nil, false); !errors.Is(err, errApart) && err != nil {
		t.Errorf("Start with no table: %v", err)
	}
}
