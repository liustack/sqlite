// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build !linux

package positions

import "testing"

func skipWherePagesStay(t *testing.T, dir string) {}

func testDropPagesLocked(t *testing.T) {}
