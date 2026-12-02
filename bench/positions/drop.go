// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package positions

import (
	"fmt"
	"time"
)

// dropTries and dropWait bound how often DropPages asks the kernel again.
// A page the kernel holds for a moment when the first advice comes (seen on
// linux 7.0: 1 page of 4883, gone at the next advice, no process had the
// file open) stays, so DropPages asks again before it calls the run broken.
const (
	dropTries = 5
	dropWait  = 20 * time.Millisecond
)

// untilDropped runs advise and then resident up to tries times, waiting
// wait times the try between them, until no page is left in memory.
func untilDropped(path string, tries int, wait time.Duration, advise func() error, resident func() (n, total int, err error)) error {
	var n, total int
	for try := range tries {
		if try > 0 {
			time.Sleep(time.Duration(try) * wait)
		}
		if err := advise(); err != nil {
			return err
		}
		var err error
		if n, total, err = resident(); err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
	}
	return fmt.Errorf("%s: %d of its %d pages are still in memory after DONTNEED %d times (locked, or in use)", path, n, total, tries)
}
