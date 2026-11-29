#!/bin/sh
# Copyright (c) 2026 The liustack/sqlite Authors.
# SPDX-License-Identifier: MIT
# Use of this source code is governed by the MIT license in LICENSE at the
# root of this repository.

# run.sh WORKDIR [BENCHTIME [COUNT]]: runs honker.test of build.sh with
# honker's own setting (synchronous=NORMAL) and with FULL.
W=$(cd "$1" && pwd) || exit 1
benchtime=${2:-3s} count=${3:-3}
export TMPDIR=$W/tmp HONKER_EXT=$W/out/libhonker_ext.so
mkdir -p "$TMPDIR"
echo "start $(date -u +%Y-%m-%dT%H:%M:%SZ) $(nproc) cores, honker v0.6.0 (350c3e596d), packages/honker-go with mattn/go-sqlite3"
for mode in normal full; do
	echo "== synchronous=$mode"
	HONKER_SYNC=$mode "$W/out/honker.test" -test.run '^$' -test.bench . -test.benchtime "$benchtime" -test.count "$count" -test.timeout 20m
done
echo "end $(date -u +%Y-%m-%dT%H:%M:%SZ)"
