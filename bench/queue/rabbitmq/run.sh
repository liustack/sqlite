#!/bin/sh
# Copyright (c) 2026 The liustack/sqlite Authors.
# SPDX-License-Identifier: MIT
# Use of this source code is governed by the MIT license in LICENSE at the
# root of this repository.

# run.sh WORKDIR [BENCHTIME [COUNT]]: starts the RabbitMQ of setup.sh, runs
# rabbit.test (go test -c in this directory, copied to WORKDIR) against a
# quorum queue and a classic queue, and stops the broker. The broker keeps
# its settings as released, and its data in WORKDIR.
W=$(cd "$1" && pwd) || exit 1
benchtime=${2:-3s} count=${3:-3}
export HOME=$W/home PATH=$W/otp/bin:$PATH TMPDIR=$W/tmp
export RABBITMQ_MNESIA_BASE=$W/rmq-data RABBITMQ_LOG_BASE=$W/rmq-log RABBITMQ_NODENAME=bench@localhost
R=$W/rabbitmq_server-4.4.1/sbin
mkdir -p "$HOME" "$RABBITMQ_MNESIA_BASE" "$RABBITMQ_LOG_BASE" "$TMPDIR"
cd "$W" || exit 1
stop() {
	"$R/rabbitmqctl" stop >/dev/null 2>&1
	sleep 2
	# epmd refuses while another node of the machine is registered with it.
	epmd -kill >/dev/null 2>&1
}
trap stop EXIT
"$R/rabbitmq-server" -detached >"$W/rmq-start.log" 2>&1
up=0
for _ in $(seq 60); do
	"$R/rabbitmqctl" await_startup --timeout 10 >/dev/null 2>&1 && {
		up=1
		break
	}
	sleep 1
done
[ $up -eq 1 ] || {
	echo "the broker did not start"
	tail -n 20 "$W/rmq-start.log"
	exit 1
}
echo "start $(date -u +%Y-%m-%dT%H:%M:%SZ) $(nproc) cores, RabbitMQ $("$R/rabbitmqctl" version), erts $(erl -noshell -eval 'io:format("~s", [erlang:system_info(version)]), halt().')"
for type in quorum classic; do
	# Publishing does not depend on the prefetch: it is measured once.
	echo "== queue=$type prefetch=1"
	RMQ_QUEUE_TYPE=$type RMQ_PREFETCH=1 ./rabbit.test -test.run '^$' -test.bench . -test.benchtime "$benchtime" -test.count "$count"
	echo "== queue=$type prefetch=100"
	RMQ_QUEUE_TYPE=$type RMQ_PREFETCH=100 ./rabbit.test -test.run '^$' -test.bench 'PopAck|Through' -test.benchtime "$benchtime" -test.count "$count"
done
echo "end $(date -u +%Y-%m-%dT%H:%M:%SZ)"
