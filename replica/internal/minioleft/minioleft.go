// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// Package minioleft keeps the MinIO of the tests from outliving a test
// process that was killed (a timeout, Ctrl-C, SIGKILL), when no cleanup runs.
// A store makes its data directory with MkdirTemp and tells Started the pid
// of its minio. The next MkdirTemp stops the minio of each directory whose
// owner is gone and removes the directory.
package minioleft

import "os"

// MkdirTemp removes what dead test processes left, then makes a data
// directory for a store owned by this process.
func MkdirTemp() (string, error) {
	cleanStale(os.TempDir())
	dir, err := os.MkdirTemp("", dirPrefix)
	if err != nil {
		return "", err
	}
	if err := writePids(dir, os.Getpid(), 0); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// Started records the pid of the minio that runs in dir.
func Started(dir string, pid int) error { return writePids(dir, os.Getpid(), pid) }
