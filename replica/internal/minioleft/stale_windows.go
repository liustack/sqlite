// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package minioleft

const dirPrefix = "s3test-minio-"

// CI does not run MinIO on windows, so there is nothing to clean.
func writePids(dir string, owner, minio int) error { return nil }

func cleanStale(parent string) {}
