// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build !windows

package replica

import "os"

// readShared reads the file name, which another process may rename a new
// file over meanwhile.
func readShared(name string) ([]byte, error) { return os.ReadFile(name) }
