#!/bin/sh
# Copyright (c) 2026 The liustack/sqlite Authors.
# SPDX-License-Identifier: MIT
# Use of this source code is governed by the MIT license in LICENSE at the
# root of this repository.

# run.sh WORKDIR [BENCHTIME [COUNT]]: runs the benchmarks of package queue,
# built into WORKDIR (go test -c -o WORKDIR/queue.test ./queue), with
# synchronous=FULL and with NORMAL. Consume and Through also run with
# Prefetch 100 and 1000 (the other benchmarks do not use it).
W=$(cd "$1" && pwd) || exit 1
benchtime=${2:-3s} count=${3:-3}
export TMPDIR=$W/tmp
mkdir -p "$TMPDIR"
echo "start $(date -u +%Y-%m-%dT%H:%M:%SZ) $(nproc) cores, liustack/sqlite ${QUEUE_COMMIT:-}"
for mode in full normal; do
	echo "== synchronous=$mode"
	QUEUE_BENCH_SYNC=$mode "$W/queue.test" -test.run '^$' -test.bench . -test.benchtime "$benchtime" -test.count "$count"
	for p in 100 1000; do
		echo "== synchronous=$mode prefetch=$p"
		QUEUE_BENCH_SYNC=$mode QUEUE_BENCH_PREFETCH=$p "$W/queue.test" -test.run '^$' -test.bench 'Consume|Through' -test.benchtime "$benchtime" -test.count "$count"
	done
done
echo "end $(date -u +%Y-%m-%dT%H:%M:%SZ)"
