// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build !windows

package capture

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/liustack/sqlite/internal/replhook"
)

// A lock of the staging that this process cannot open, such as one of
// another user, counts as held: the process that holds it may be uploading.
func TestUnreadableLockHeld(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens any file")
	}
	name := filepath.Join(t.TempDir(), "app.db")
	if err := os.MkdirAll(name+"-replica", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replhook.LockFile(name), nil, 0); err != nil {
		t.Fatal(err)
	}
	if !Replicated(name) {
		t.Error("Replicated: false for a lock it cannot open")
	}
	if !replhook.Held(name) {
		t.Error("Held: false for a lock it cannot open")
	}
	if _, err := TryLockStaging(name); err == nil {
		t.Error("TryLockStaging took a lock it cannot open")
	}
}
