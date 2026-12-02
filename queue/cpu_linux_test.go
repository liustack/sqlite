// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// processWait is how long the threads of the process were ready to run and
// waited for a CPU so far, all of them together, as the system counts it:
// the second number of /proc/self/task/<tid>/schedstat, in nanoseconds. A
// thread that ended takes its count with it.
func processWait() (time.Duration, error) {
	tasks, err := filepath.Glob("/proc/self/task/*/schedstat")
	if err != nil {
		return 0, err
	}
	if len(tasks) == 0 {
		return -1, nil
	}
	var sum time.Duration
	for _, p := range tasks {
		b, err := os.ReadFile(p)
		if os.IsNotExist(err) {
			continue // the thread ended
		}
		if err != nil {
			return 0, err
		}
		f := bytes.Fields(b)
		if len(f) < 2 {
			return -1, nil
		}
		n, err := strconv.ParseInt(string(f[1]), 10, 64)
		if err != nil {
			return 0, err
		}
		sum += time.Duration(n)
	}
	return sum, nil
}
