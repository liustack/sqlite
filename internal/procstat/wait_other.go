// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build !darwin && !linux && !windows

package procstat

import "time"

// Wait is how long the threads of the process waited for a CPU, -1: the
// system does not say.
func Wait() (time.Duration, error) { return -1, nil }
