// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package bench

import (
	"runtime"
	"testing"
)

// TestReadTxLeavesNoHeap checks that BenchmarkDirectReadTx, run on one P as
// the published sets of one thread run it, leaves the heap as it found it.
// database/sql starts a goroutine for each transaction and each query in
// one. A loop that never blocks does not let them run, and they pile up by
// the ten thousand. They end, but Go never frees a goroutine it made, so
// each later benchmark of the process ran with 1 to 4 MB more of live heap
// on linux/amd64 (19 MB on darwin/arm64), which every collection marks:
// Large was 26% to 43% slower after it, for each driver.
func TestReadTxLeavesNoHeap(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	// The fixture stays for the process: make it before the first reading.
	fixturePath(t, "items", fillItems)
	before := heap()
	r := testing.Benchmark(BenchmarkDirectReadTx)
	if r.N == 0 {
		t.Fatal("BenchmarkDirectReadTx failed")
	}
	after := heap()
	grew := float64(int64(after)-int64(before)) / (1 << 20)
	t.Logf("BenchmarkDirectReadTx (%d ops) left the heap %.2f MB larger", r.N, grew)
	if grew > 1 {
		t.Error("it should leave less than 1 MB")
	}
}
