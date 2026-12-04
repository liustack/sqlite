// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replica

import (
	"errors"
	"fmt"

	"github.com/superfly/ltx"
)

// A DivergedError is the error of Start when the database holds data the
// replica does not lead to. errors.Is(err, ErrDiverged) holds.
type DivergedError struct {
	Path string // the database
	URL  string // the replica
	TXID uint64 // where the replica ends
	// Staged says the database holds nothing, and its staging folder holds
	// changes the replica does not lead to.
	Staged bool
	// Written says another program wrote to the new database while the
	// replica was restored into it.
	Written bool
}

func (e *DivergedError) Error() string {
	ways := fmt.Sprintf("If the replica holds the data you want (a new machine, a database made again by a migration or a test): "+
		"stop every process that has %[1]s open, call replica.RemoveLocal, and start again with replica.Start called before anything writes to the database, "+
		"migrations too, also those another process runs: Start restores the replica. "+
		"The database only goes forward: a database whose data the replica does not hold cannot become the replica's state. "+
		"RemoveLocal keeps it, moved aside, when the replica does not hold all of it.", e.Path)
	switch {
	case e.Staged:
		return fmt.Sprintf("%v: %s holds nothing, and its staging folder %s-replica holds changes that %s does not lead to (it ends at TXID %s). %s",
			ErrDiverged, e.Path, e.Path, e.URL, ltx.TXID(e.TXID), ways)
	case e.Written:
		return fmt.Sprintf("%v: another program wrote to %s while %s was restored into it: nothing was copied over it. %s", ErrDiverged, e.Path, e.URL, ways)
	}
	return fmt.Sprintf("%v: %s ends at TXID %s, and %s holds data it does not lead to. %s", ErrDiverged, e.URL, ltx.TXID(e.TXID), e.Path, ways)
}

func (e *DivergedError) Unwrap() error { return ErrDiverged }

// ErrOtherReplica is under the error of Start when another process of the
// machine replicates the database to another replica.
var ErrOtherReplica = errors.New("replica: another process replicates the database to another replica")

// An OtherReplicaError is the error of Start when another process of the
// machine replicates the database to another replica than Store.URL says.
// errors.Is(err, ErrOtherReplica) holds.
type OtherReplicaError struct {
	Path      string // the database
	PID       int    // the process that replicates it
	HolderURL string // the replica it replicates to
	URL       string // the replica of this process
}

func (e *OtherReplicaError) Error() string {
	return fmt.Sprintf("replica: %s is replicated by pid %d to %s, not %s", e.Path, e.PID, e.HolderURL, e.URL)
}

func (e *OtherReplicaError) Unwrap() error { return ErrOtherReplica }

// A CloseError is the error of db.Close when what was staged could not all
// be uploaded: it stays staged for the next Start.
type CloseError struct {
	Path    string // the database
	Pending int64  // the bytes staged and not uploaded
	Dir     string // where they stay
	Err     error  // why the upload failed
}

func (e *CloseError) Error() string {
	return fmt.Sprintf("replica: %d bytes staged and not uploaded stay in %s for the next replica.Start: %v", e.Pending, e.Dir, e.Err)
}

func (e *CloseError) Unwrap() error { return e.Err }
