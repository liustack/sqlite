#!/bin/sh
# Copyright (c) 2026 The liustack/sqlite Authors.
# SPDX-License-Identifier: MIT
# Use of this source code is governed by the MIT license in LICENSE at the
# root of this repository.

# run.sh WORKDIR [BENCHTIME [COUNT]]: runs the benchmarks of package queue,
# built into WORKDIR (go test -c -o WORKDIR/queue.test ./queue), with
# synchronous=FULL and with NORMAL.
W=$(cd "$1" && pwd) || exit 1
benchtime=${2:-3s} count=${3:-3}
export TMPDIR=$W/tmp
mkdir -p "$TMPDIR"
echo "start $(date -u +%Y-%m-%dT%H:%M:%SZ) $(nproc) cores, liustack/sqlite ${QUEUE_COMMIT:-}"
for mode in full normal; do
	echo "== synchronous=$mode"
	QUEUE_BENCH_SYNC=$mode "$W/queue.test" -test.run '^$' -test.bench . -test.benchtime "$benchtime" -test.count "$count"
done
echo "end $(date -u +%Y-%m-%dT%H:%M:%SZ)"
