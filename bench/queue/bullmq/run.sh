#!/bin/sh
# Copyright (c) 2026 The liustack/sqlite Authors.
# SPDX-License-Identifier: MIT
# Use of this source code is governed by the MIT license in LICENSE at the
# root of this repository.

# run.sh WORKDIR [SECS [COUNT]]: runs bench.mjs against the Redis of
# setup.sh, once with appendfsync always (Redis answers a write after it is
# on the disk) and once with appendfsync everysec. Redis keeps its other
# settings as released, and its data in WORKDIR.
W=$(cd "$1" && pwd) || exit 1
export BENCH_SECS=${2:-3} BENCH_COUNT=${3:-3} REDIS_PORT=${REDIS_PORT:-6390}
export PATH=$W/node/bin:$PATH TMPDIR=$W/tmp
cli() { "$W/redis/src/redis-cli" -p "$REDIS_PORT" "$@"; }
pid=
stop() {
	[ -n "$pid" ] || return 0
	cli shutdown nosave >/dev/null 2>&1
	wait "$pid" 2>/dev/null
	pid=
}
trap stop EXIT
# Another Redis on the port would be measured, and then stopped.
[ "$(cli ping 2>/dev/null)" = PONG ] && {
	echo "port $REDIS_PORT is in use"
	exit 1
}
echo "start $(date -u +%Y-%m-%dT%H:%M:%SZ) $(nproc) cores, BullMQ 6.7.10, ioredis 6.1.0, $("$W/redis/src/redis-server" --version | cut -d' ' -f1-3), node $(node --version)"
for mode in always everysec; do
	rm -rf "$W/redis-data"
	mkdir -p "$W/redis-data"
	"$W/redis/src/redis-server" --port "$REDIS_PORT" --bind 127.0.0.1 --dir "$W/redis-data" \
		--appendonly yes --appendfsync "$mode" --save "" >"$W/redis-$mode.log" 2>&1 &
	pid=$!
	up=0
	for _ in $(seq 30); do
		[ "$(cli ping 2>/dev/null)" = PONG ] && {
			up=1
			break
		}
		sleep 1
	done
	[ $up -eq 1 ] || {
		echo "Redis did not start"
		tail -n 20 "$W/redis-$mode.log"
		exit 1
	}
	echo "== appendfsync=$mode"
	(cd "$W/bench" && node bench.mjs) || exit 1
	stop
done
echo "end $(date -u +%Y-%m-%dT%H:%M:%SZ)"
