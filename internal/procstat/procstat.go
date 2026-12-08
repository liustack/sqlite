// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// Package procstat reads what the system counts of the process: the CPU
// time it used and how long its threads waited for a CPU. The tests read
// them to tell a time the system did not run the process from one in which
// it ran (for the stalls they record). Only tests import it.
package procstat
