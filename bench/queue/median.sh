#!/bin/sh
# Copyright (c) 2026 The liustack/sqlite Authors.
# SPDX-License-Identifier: MIT
# Use of this source code is governed by the MIT license in LICENSE at the
# root of this repository.

# median.sh FILE...: the middle msg/s of each benchmark in the outputs of
# runs, under the file and the setting it ran with (the "== ..." lines).
awk '
FNR == 1 { mode = "" }
/^==/ { sub(/^== /, ""); mode = $0 }
/^Benchmark/ {
	k = FILENAME "\t" mode "\t" $1
	if (!(k in n)) order[++keys] = k
	for (i = 2; i <= NF; i++) if ($i == "msg/s") v[k, ++n[k]] = $(i - 1) + 0
}
END {
	for (j = 1; j <= keys; j++) {
		k = order[j]
		# The values of one benchmark, sorted: the middle one.
		for (a = 1; a <= n[k]; a++) for (b = a + 1; b <= n[k]; b++) if (v[k, b] < v[k, a]) { t = v[k, a]; v[k, a] = v[k, b]; v[k, b] = t }
		printf "%s\t%d\n", k, v[k, int((n[k] + 1) / 2)]
	}
}' "$@"
