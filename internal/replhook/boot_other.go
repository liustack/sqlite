// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build !linux && !darwin && !windows

package replhook

// bootIdentity is unknown on the systems the driver does not run on.
func bootIdentity() string { return "" }
