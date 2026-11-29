#!/bin/sh
# Copyright (c) 2026 The liustack/sqlite Authors.
# SPDX-License-Identifier: MIT
# Use of this source code is governed by the MIT license in LICENSE at the
# root of this repository.

# setup.sh WORKDIR: on linux/amd64 with gcc and make, downloads Node, builds
# Redis from its source and installs BullMQ, all into WORKDIR. Nothing is
# installed on the machine.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
W=$(mkdir -p "$1" && cd "$1" && pwd)
mkdir -p "$W/dl" "$W/node" "$W/redis" "$W/bench" "$W/tmp"
cd "$W/dl"
curl -fsSL -o node.tar.xz https://nodejs.org/dist/v26.13.1/node-v26.13.1-linux-x64.tar.xz
curl -fsSL -o redis.tar.gz https://download.redis.io/releases/redis-8.12.0.tar.gz
sha256sum -c - <<SUMS
5c063e46bab0fbc1c17cc445d7ff129cbdcd0471be6ed83b6ab864f8143bc864  node.tar.xz
b0100a879b2d45dc97d8fda941127609d648f8913008db1b65a2f72a8ae36c8b  redis.tar.gz
SUMS
tar -xJf node.tar.xz -C "$W/node" --strip-components=1
tar -xzf redis.tar.gz -C "$W/redis" --strip-components=1
# Only the server: the modules Redis can be built with are not used here.
(make -C "$W/redis/src" -j"$(nproc)" BUILD_TLS=no >"$W/redis-build.log" 2>&1 || {
	tail -n 20 "$W/redis-build.log"
	exit 1
})
cp "$here/package.json" "$here/package-lock.json" "$here/bench.mjs" "$W/bench/"
export PATH=$W/node/bin:$PATH TMPDIR=$W/tmp npm_config_cache=$W/npm-cache
(cd "$W/bench" && npm ci --ignore-scripts --no-audit --no-fund)
"$W/redis/src/redis-server" --version
node --version
