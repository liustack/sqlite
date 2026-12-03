// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replica

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The state file, <db>-replica/state, is what the process that holds the
// lock of the staging of a database tells the other processes of the
// machine: who it is, whether it is ready, where it replicates to and how
// far the replica is. Only that process writes it, each time to a new file
// that it renames over the old one, so a reader sees one whole state or
// the one before. The other processes read it and nothing else: they never
// reach the store.
type stateFile struct {
	PID   int    `json:"pid"`
	ID    string `json:"id"`    // new each time a process takes the lock
	Phase string `json:"phase"` // phaseStarting, phaseReady or phaseClosed
	URL   string `json:"url"`   // of the replica, which holds no secret

	// Latest is the newest state uploaded, and WAL where in the WAL each
	// of the last generations was uploaded up to, oldest first.
	Latest     uint64    `json:"latest_txid,omitempty"`
	LatestTime time.Time `json:"latest_time,omitzero"`
	WAL        []walMark `json:"wal,omitempty"`

	// What keeps the replica behind: the kind of the error (errKind) and
	// its text.
	ErrKind string `json:"err_kind,omitempty"`
	Err     string `json:"err,omitempty"`
	// Oldest is when the oldest staged commit not uploaded was staged, in
	// Unix milliseconds, 0 for none, and Pending the bytes staged and not
	// uploaded.
	Oldest  int64 `json:"oldest_ms,omitempty"`
	Pending int64 `json:"pending,omitempty"`
}

// The phases of the holder.
const (
	phaseStarting = "starting" // Start runs: checks the replica, or restores it
	phaseReady    = "ready"    // the other processes may write
	phaseClosed   = "closed"   // db.Close let the lock go
)

// walMark is how far a generation of the WAL was uploaded: up to frame
// Frame of the WAL of salt Salt (csqlite.Conn.WALNow), in TXID.
type walMark struct {
	Salt  uint32 `json:"salt"`
	Frame uint32 `json:"frame"`
	TXID  uint64 `json:"txid"`
}

// walMarks is how many generations of the WAL the state file keeps.
const walMarks = 64

// addMark adds to marks the upload of TXID txid, which ends at frame frame
// of the WAL of salt salt.
func addMark(marks []walMark, salt, frame uint32, txid uint64) []walMark {
	if n := len(marks); n > 0 && marks[n-1].Salt == salt {
		if txid > marks[n-1].TXID {
			marks[n-1] = walMark{salt, frame, txid}
		}
		return marks
	}
	marks = append(marks, walMark{salt, frame, txid})
	if len(marks) > walMarks {
		marks = marks[len(marks)-walMarks:]
	}
	return marks
}

// covers says the uploads marks says hold frame frame of the WAL of salt
// salt: that generation was uploaded past it, or a later one was uploaded,
// which the holder starts only once it staged all of the one before.
func covers(marks []walMark, salt, frame uint32) bool {
	for i, m := range marks {
		if m.Salt == salt {
			return i < len(marks)-1 || m.Frame >= frame
		}
	}
	return false
}

// The kinds of error of the state file.
const (
	errKindConflict    = "conflict"
	errKindStagingFull = "staging-full"
	errKindOther       = "other"
)

// errKind is the kind of err, for the state file.
func errKind(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrConflict):
		return errKindConflict
	case errors.Is(err, ErrStagingFull):
		return errKindStagingFull
	}
	return errKindOther
}

// holderError is an error of the holder, read from the state file.
type holderError struct {
	text string
	kind error // the sentinel of its kind, nil for none
}

func (e *holderError) Error() string { return e.text }
func (e *holderError) Unwrap() error { return e.kind }

// err is the error of the holder s says, nil for none.
func (s stateFile) err() error {
	if s.ErrKind == "" {
		return nil
	}
	e := &holderError{text: s.Err}
	switch s.ErrKind {
	case errKindConflict:
		e.kind = ErrConflict
	case errKindStagingFull:
		e.kind = ErrStagingFull
	}
	return e
}

// statePath is the state file of the database name.
func statePath(name string) string { return filepath.Join(name+"-replica", "state") }

// writeStateFile writes s as the state file of the database name.
func writeStateFile(name string, s stateFile) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	path := statePath(name)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// readStateFile reads the state file of the database name. ok is false when
// there is none.
func readStateFile(name string) (s stateFile, ok bool, err error) {
	b, err := os.ReadFile(statePath(name))
	if errors.Is(err, os.ErrNotExist) {
		return stateFile{}, false, nil
	} else if err != nil {
		return stateFile{}, false, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return stateFile{}, false, err
	}
	return s, true, nil
}

// live says s was written by a process that runs now and holds the lock,
// as far as can be told: its pid is alive and it did not let the lock go.
// A pid that a new process took in between is not told apart.
func (s stateFile) live() bool {
	return s.PID > 0 && s.PID != os.Getpid() && s.Phase != phaseClosed && alive(s.PID)
}

// newID is a random id for a state file.
func newID() string {
	var b [8]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// sameReplica says the URLs a and b name the same replica: the same bucket
// and path. The endpoint and the region are how a process reaches the
// store, which may differ between processes of the machine.
func sameReplica(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	if err1 != nil || err2 != nil {
		return a == b
	}
	return ua.Scheme == ub.Scheme && ua.Host == ub.Host && strings.Trim(ua.Path, "/") == strings.Trim(ub.Path, "/")
}
