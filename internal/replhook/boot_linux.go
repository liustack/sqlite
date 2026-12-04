// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replhook

import (
	"os"
	"strings"
)

// bootIdentity is the boot ID of the kernel and the time namespace of the
// process: CLOCK_BOOTTIME differs between time namespaces.
func bootIdentity() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	// Not there before Linux 5.6, which has no time namespaces.
	ns, _ := os.Readlink("/proc/self/ns/time")
	return strings.TrimSpace(string(b)) + " " + ns
}
