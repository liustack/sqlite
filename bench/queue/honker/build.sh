#!/bin/sh
# Copyright (c) 2026 The liustack/sqlite Authors.
# SPDX-License-Identifier: MIT
# Use of this source code is governed by the MIT license in LICENSE at the
# root of this repository.

# build.sh WORKDIR: on linux/amd64 with gcc and git, builds honker's
# loadable extension and the benchmarks of this directory into WORKDIR/out,
# with a Go and a Rust downloaded into WORKDIR. Nothing is installed on the
# machine.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
W=$(mkdir -p "$1" && cd "$1" && pwd)
export CARGO_HOME=$W/cargo RUSTUP_HOME=$W/rustup GOPATH=$W/gopath GOCACHE=$W/gocache GOFLAGS=-modcacherw
export PATH=$W/go/bin:$W/cargo/bin:$PATH TMPDIR=$W/tmp
mkdir -p "$W/tmp" "$W/out" "$W/bench"
cd "$W"
[ -x go/bin/go ] || {
	curl -fsSL -o go.tar.gz https://go.dev/dl/go1.27.2.linux-amd64.tar.gz
	echo "ecbadb99091a3f46e31f5f934b068b1864eafa7995211b39eaddf76996045fe5  go.tar.gz" | sha256sum -c -
	tar -xzf go.tar.gz
}
# rustup installs the stable Rust of the day. honker is pinned by its commit.
[ -x cargo/bin/cargo ] || curl -fsSL https://sh.rustup.rs | sh -s -- -y --no-modify-path --profile minimal >/dev/null 2>&1
[ -d honker ] || git clone -q --depth 1 --branch v0.6.0 https://github.com/russellromney/honker.git
[ "$(cd honker && git rev-parse HEAD)" = 350c3e596dfb88dd5cc0b8e0aba963817fbbf561 ]
(cd honker && cargo build --release -p honker-extension 2>&1 | tail -n 2)
cp honker/target/release/libhonker_ext.so out/
# The copy of honker's Go binding the benchmarks use. The binding sets
# synchronous=NORMAL on every connection and has no option for another, so
# the one change is that HONKER_SYNC=full makes it FULL.
rm -rf honker-go && cp -r honker/packages/honker-go honker-go
grep -q 'PRAGMA synchronous = NORMAL;' honker-go/honker.go
sed -i 's/^const defaultPragmas = `/var defaultPragmas = strings.Replace(`/; s/^PRAGMA wal_autocheckpoint = 10000;$/&\n`, "synchronous = NORMAL", "synchronous = "+syncMode(), 1)\n\nfunc syncMode() string {\n\tif os.Getenv("HONKER_SYNC") == "full" {\n\t\treturn "FULL"\n\t}\n\treturn "NORMAL"\n}\n\nvar _ = `/' honker-go/honker.go
cp "$here"/*_test.go "$here/go.mod" "$here/go.sum" "$W/bench/"
cd "$W/bench"
go vet ./...
CGO_ENABLED=1 go test -c -o "$W/out/honker.test" .
ls -l "$W/out"
