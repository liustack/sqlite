#!/bin/sh
# Copyright (c) 2026 The liustack/sqlite Authors.
# SPDX-License-Identifier: MIT
# Use of this source code is governed by the MIT license in LICENSE at the
# root of this repository.

# Traced loads of two processes: main, fix/busy-poll before its checkpoint
# fix (a0) and with it (a0fix), in turn, three rounds. The server writes
# until the command has ended. Each run is analyzed at once (xan). The
# traces of round 1 are kept in traces/. Measurement only, never merged.
set -u
mkdir -p traces
one() { # round build name args...
  r=$1; b=$2; name=$3; shift 3
  d=traces/$name-$b-$r
  mkdir -p $d
  echo "== $name $b round $r"
  ./bin/xproc-$b.exe -run "$@" -trace $d 2>&1 | grep -v '^tick' | sed 's/ all=\[.*//'
  ./bin/xan.exe $d
  [ "$r" = 1 ] || rm -rf $d
}
for r in 1 2 3; do
  case $r in 1) order="main a0 a0fix";; 2) order="a0fix a0 main";; 3) order="a0 a0fix main";; esac
  for b in $order; do
    one $r $b p2full -g 64 -dur 60s -k 30 -gap 20ms
    one $r $b p2normal -g 64 -dur 60s -k 30 -gap 20ms -sync NORMAL
    one $r $b b2bfull -g 64 -dur 60s -k 2000 -gap 0
    one $r $b b2bnormal -g 64 -dur 60s -k 20000 -gap 0 -sync NORMAL
    one $r $b alonefull -nocmd -g 64 -dur 5s
    one $r $b alonenormal -nocmd -g 64 -dur 5s -sync NORMAL
  done
done
echo "#### done"
