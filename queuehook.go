// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"errors"
	"os"

	"github.com/liustack/sqlite/internal/queuehook"
)

func init() {
	queuehook.Of = signalOfConn
}

// signalOfConn is queuehook.Of.
func signalOfConn(driverConn any) (*queuehook.Signal, error) {
	c, ok := driverConn.(*conn)
	if !ok {
		return nil, errors.New("sqlite: not a connection of github.com/liustack/sqlite")
	}
	if c.wl == nil {
		return nil, errors.New("sqlite: the database has no file")
	}
	writeLocks.Lock()
	defer writeLocks.Unlock()
	return signalOfFile(c.wl.file), nil
}

// signalOfFile is the signal of file, made when first asked for and given to
// the write lock the file has now. writeLocks is held.
func signalOfFile(file os.FileInfo) *queuehook.Signal {
	for _, fs := range writeLocks.signals {
		if os.SameFile(fs.file, file) {
			return fs.s
		}
	}
	s := &queuehook.Signal{}
	writeLocks.signals = append(writeLocks.signals, fileSignal{file, s})
	if l := findWriteLock(file); l != nil {
		l.signal.Store(s)
	}
	return s
}
