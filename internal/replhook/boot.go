// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replhook

import (
	"hash/fnv"
	"sync"
)

// BootID tells this boot of the machine, and this clock, from any other:
// the values of Clock of one say nothing of another. 0 where the system
// gives no such identity.
func BootID() int64 {
	bootOnce.Do(func() {
		if id := bootIdentity(); id != "" {
			h := fnv.New64a()
			h.Write([]byte(id))
			bootID = int64(h.Sum64() | 1)
		}
	})
	return bootID
}

var (
	bootOnce sync.Once
	bootID   int64
)
