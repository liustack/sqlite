// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build !linux && !darwin && !windows

package replhook

import "time"

var clockStart = time.Now()

// sysClock is Go's monotonic clock in nanoseconds, on the systems the
// driver does not run on.
func sysClock() int64 { return int64(time.Since(clockStart)) }
