---
summary: 'How fast the driver is against mattn/go-sqlite3 (cgo), modernc.org/sqlite and ncruces/go-sqlite3, on linux/amd64 and darwin/arm64, how many writes get database is locked when many write at once (on linux and on Windows x64 and Arm), against SQLite in C, what replication costs, and how the numbers were taken'
read_when:
  - Asked how fast the driver is, or how it compares with other drivers
  - Changing something on the path of a query or a commit, to measure it again
  - Publishing numbers
audience: users
---

# Go SQLite driver benchmarks: mattn, modernc, ncruces

English · [简体中文](benchmarks.zh-CN.md)

The workloads, the settings and how to run them are in [bench/README.md](../bench/README.md). In short: WAL, `synchronous=NORMAL` (`InsertParallelFull`: `FULL`), one `*sql.DB` per benchmark, a file of its own each time, the same settings checked on every driver. Several workloads follow [cvilsmeier/go-sqlite-bench](https://github.com/cvilsmeier/go-sqlite-bench), and every workload checks what it reads. The drivers took turns, one run of every benchmark each, each round starting with the next driver, so that other load on the machine fell on all of them alike. Each cell is the median of the rounds and `±` its 95% confidence interval. The best of a row is in bold when its interval overlaps no other driver's. The tables are written by `bench/cmd/benchrun` from `bench/published/`, never by hand.

| Driver | Version | Built with |
| --- | --- | --- |
| this driver | the commit of each section | C compiled to Go assembly, `CGO_ENABLED=0` |
| mattn/go-sqlite3 | v1.14.52 | cgo |
| modernc.org/sqlite | v1.61.1 | C translated to Go |
| ncruces/go-sqlite3 | v0.36.0 | SQLite as wasm, translated to Go by wasm2go |

## linux/amd64

A Google Cloud VM (t2d-standard-4), AMD EPYC 7B13, 4 cores with one thread each. System calls are slow on it (`getppid` takes 415 ns), so everything that locks or writes a file costs more than on a desktop. The disk is a persistent disk of the VM: a commit with its fsync takes about 1.3 to 1.4 ms.

### One thread

`GOMAXPROCS=1`, pinned to one core. The goroutines of the parallel workloads take turns on it.

<!-- bench:linux-amd64-1thread -->
Commit `964ffa9`, Go 1.27.4, AMD EPYC 7B13, Linux 7.0.0-1018-gcp x86_64, GOMAXPROCS 1 of 1 threads, 2026-12-08. The median of 6 runs, ± is its 95% confidence interval. Load average (1, 5, 15 minutes) before: 0.27 0.79 0.92, after: 1.19 1.20 1.11.

Time per op, lower is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert | **22.6 µs** ±1% | 23.6 µs ±3% | 26.7 µs ±2% | 24.6 µs ±2% |
| InsertTx | **1.47 ms** ±1% | 1.63 ms ±1% | 2.17 ms ±1% | 1.86 ms ±1% |
| Point | **3.83 µs** ±1% | 7.36 µs ±1% | 9.27 µs ±2% | 7.13 µs ±2% |
| Scan | **34.0 ms** ±2% | 80.0 ms ±3% | 74.9 ms ±1% | 54.7 ms ±1% |
| Aggregate | 2.86 ms ±0% | 2.88 ms ±1% | 4.94 ms ±4% | 4.78 ms ±1% |
| PointParallel | **3.83 µs** ±1% | 7.31 µs ±1% | 9.32 µs ±2% | 7.11 µs ±1% |
| InsertParallel/g=1 | **22.5 µs** ±1% | 23.7 µs ±3% | 26.8 µs ±1% | 24.4 µs ±3% |
| InsertParallel/g=8 | 22.9 µs ±1% | **21.2 µs** ±14% | 25.1 µs ±6% | 24.4 µs ±2% |
| InsertParallel/g=64 | 20.9 µs ±2% | 21.6 µs ±12% | 29.2 µs ±17% | 29.9 µs ±4% |
| InsertParallelFull/g=1 | 1.40 ms ±3% | 1.38 ms ±3% | 1.35 ms ±8% | 1.38 ms ±8% |
| InsertParallelFull/g=8 | **353 µs** ±3% | 3.29 ms ±30% | 3.10 ms ±17% | 1.39 ms ±6% |
| InsertParallelFull/g=64 | **32.5 µs** ±12% | 5.46 ms ±31% | 8.84 ms ±43% | 1.56 ms ±9% |
| DirectPoint | **3.61 µs** ±2% | 12.1 µs ±1% | 16.5 µs ±1% | 13.3 µs ±2% |
| DirectReadTx | **10.8 µs** ±2% | 31.4 µs ±3% | 44.2 µs ±1% | 39.9 µs ±3% |
| DirectInsert | **22.7 µs** ±0% | 26.8 µs ±1% | 32.5 µs ±2% | 30.0 µs ±2% |
| Real/insert | **1.60 ms** ±1% | 1.81 ms ±3% | 2.26 ms ±1% | 2.11 ms ±1% |
| Real/query | **481 µs** ±1% | 886 µs ±4% | 1.13 ms ±1% | 828 µs ±1% |
| Many/n=10 | **8.92 µs** ±2% | 16.3 µs ±1% | 17.9 µs ±1% | 14.2 µs ±1% |
| Many/n=100 | **59.0 µs** ±1% | 105 µs ±1% | 103 µs ±1% | 82.5 µs ±1% |
| Many/n=1000 | **587 µs** ±1% | 1.01 ms ±2% | 969 µs ±1% | 786 µs ±1% |
| Large/size=50k | 2.27 ms ±4% | 2.11 ms ±6% | 2.44 ms ±4% | 2.35 ms ±2% |
| Large/size=200k | 9.22 ms ±2% | **8.34 ms** ±2% | 9.38 ms ±1% | 9.31 ms ±1% |
| Readers/g=2 | **34.4 ms** ±2% | 82.6 ms ±2% | 76.3 ms ±1% | 54.6 ms ±0% |
| Readers/g=4 | **34.7 ms** ±1% | 82.6 ms ±1% | 76.5 ms ±3% | 54.9 ms ±1% |
| Readers/g=8 | **34.8 ms** ±1% | 83.1 ms ±1% | 77.4 ms ±2% | 55.3 ms ±2% |
| ReadWrite | **2.77 µs** ±6% | 4.36 µs ±8% | 6.49 µs ±8% | 8.21 µs ±3% |
| Like | 9.38 ms ±3% | **8.30 ms** ±2% | 20.6 ms ±1% | 21.0 ms ±1% |
| NameIndex | **6.00 µs** ±1% | 9.27 µs ±1% | 11.2 µs ±2% | 9.68 µs ±1% |
| geomean | 216 µs | 407 µs | 491 µs | 395 µs |

Rates, higher is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Large/size=50k | 2201 MB/s ±4% | 2368 MB/s ±6% | 2046 MB/s ±4% | 2127 MB/s ±2% |
| Large/size=200k | 2170 MB/s ±2% | **2398 MB/s** ±2% | 2131 MB/s ±1% | 2149 MB/s ±1% |
| ReadWrite | 5335 writes/s ±44% | 3957 writes/s ±40% | 6696 writes/s ±28% | 5261 writes/s ±14% |

Allocations per op, lower is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert | 6 | 6 | 7 | **5** |
| InsertTx | 6.50k | 6.51k | 7.50k | **4.76k** |
| Point | **15** | 19 | 31 | 18 |
| Scan | **400k** | 800k | 800k | **400k** |
| Aggregate | **1.01k** | 2.00k | 2.01k | **1.01k** |
| PointParallel | **14** | 18 | 30 | 18 |
| InsertParallel/g=1 | 6 | **5** | 6 | **5** |
| InsertParallel/g=8 | **6** | **6** | 7 | **6** |
| InsertParallel/g=64 | **6** | **6** | 7 | 7 |
| InsertParallelFull/g=1 | **5** | **5** | 6 | **5** |
| InsertParallelFull/g=8 | 10 | **6** | 7 | 17 |
| InsertParallelFull/g=64 | **11** | 22 | 44 | 114 |
| DirectPoint | **13** | 34 | 30 | 20 |
| DirectReadTx | **62** | 131 | 115 | 85 |
| DirectInsert | **6** | 8 | 7 | 7 |
| Real/insert | 4.63k | 4.63k | 5.04k | **2.95k** |
| Real/query | **4.41k** | 7.90k | 7.93k | 4.44k |
| Many/n=10 | **58** | 78 | 90 | 67 |
| Many/n=100 | **508** | 708 | 720 | 517 |
| Many/n=1000 | **5.75k** | 8.50k | 8.51k | 5.76k |
| Large/size=50k | **408** | 608 | 620 | 417 |
| Large/size=200k | **408** | 608 | 620 | 417 |
| Readers/g=2 | **400k** | 800k | 800k | **400k** |
| Readers/g=4 | **400k** | 800k | 800k | **400k** |
| Readers/g=8 | **400k** | 800k | 800k | **400k** |
| ReadWrite | **15** | 19 | 31 | 19 |
| Like | **10** | 12 | 18 | 12 |
| NameIndex | **13** | 14 | 21 | 14 |

<!-- /bench:linux-amd64-1thread -->

### All 4 cores

Nothing else running on the machine. Only the workloads that use several goroutines.

<!-- bench:linux-amd64-4threads -->
Commit `964ffa9`, Go 1.27.4, AMD EPYC 7B13, Linux 7.0.0-1018-gcp x86_64, GOMAXPROCS 4 of 4 threads, 2026-12-08. The median of 6 runs, ± is its 95% confidence interval. Load average (1, 5, 15 minutes) before: 0.26 0.88 1.00, after: 2.49 2.08 1.57.

Time per op, lower is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| PointParallel | **1.65 µs** ±18% | 2.85 µs ±9% | 3.95 µs ±5% | 2.71 µs ±11% |
| InsertParallel/g=1 | 22.9 µs ±1% | 22.7 µs ±1% | 25.5 µs ±2% | 23.5 µs ±1% |
| InsertParallel/g=8 | **10.9 µs** ±3% | 19.9 µs ±13% | 25.9 µs ±6% | 23.8 µs ±1% |
| InsertParallel/g=64 | **3.56 µs** ±7% | 22.5 µs ±6% | 29.5 µs ±6% | 29.2 µs ±8% |
| InsertParallelFull/g=1 | 1.37 ms ±1% | 1.35 ms ±13% | 1.37 ms ±5% | 1.39 ms ±5% |
| InsertParallelFull/g=8 | **349 µs** ±8% | 1.87 ms ±12% | 2.00 ms ±16% | 1.37 ms ±5% |
| InsertParallelFull/g=64 | **31.6 µs** ±13% | 26.0 ms ±14% | 32.0 ms ±51% | 1.47 ms ±4% |
| Readers/g=2 | **16.7 ms** ±3% | 39.3 ms ±3% | 37.5 ms ±4% | 28.2 ms ±2% |
| Readers/g=4 | **9.63 ms** ±9% | 21.5 ms ±11% | 21.9 ms ±8% | 14.9 ms ±4% |
| Readers/g=8 | **9.02 ms** ±3% | 21.0 ms ±3% | 20.4 ms ±5% | 14.8 ms ±4% |
| ReadWrite | **2.65 µs** ±11% | 4.97 µs ±17% | 7.24 µs ±17% | 4.55 µs ±18% |
| geomean | 122 µs | 454 µs | 524 µs | 319 µs |

Rates, higher is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| ReadWrite | **39070 writes/s** ±9% | 15084 writes/s ±8% | 4560 writes/s ±13% | 26590 writes/s ±6% |

Allocations per op, lower is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| PointParallel | **14** | 18 | 30 | 19 |
| InsertParallel/g=1 | 6 | **5** | 6 | **5** |
| InsertParallel/g=8 | 10 | **6** | 7 | **6** |
| InsertParallel/g=64 | 11 | **6** | 7 | 8 |
| InsertParallelFull/g=1 | **5** | **5** | 6 | **5** |
| InsertParallelFull/g=8 | 10 | **6** | 7 | 16 |
| InsertParallelFull/g=64 | **11** | 44 | 54 | 102 |
| Readers/g=2 | **400k** | 800k | 800k | **400k** |
| Readers/g=4 | **400k** | 800k | 800k | **400k** |
| Readers/g=8 | **400k** | 800k | 800k | **400k** |
| ReadWrite | **15** | 19 | 31 | 19 |

<!-- /bench:linux-amd64-4threads -->

## darwin/arm64

<!-- bench:darwin-arm64 -->
Commit `006a452`, Go 1.27.2, Apple M4, Darwin 24.3.0 arm64, GOMAXPROCS 10 of 10 threads, 2026-12-06. The median of 10 runs, ± is its 95% confidence interval. Load average (1, 5, 15 minutes) before: 2.54 3.73 3.21, after: 4.95 4.33 3.85.

Time per op, lower is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert | 6.19 µs ±2% | 5.99 µs ±6% | 7.36 µs ±5% | 7.04 µs ±2% |
| InsertTx | **481 µs** ±5% | 547 µs ±5% | 745 µs ±5% | 566 µs ±3% |
| Point | **1.12 µs** ±6% | 1.93 µs ±1% | 2.79 µs ±2% | 2.03 µs ±1% |
| Scan | **13.9 ms** ±1% | 29.7 ms ±4% | 29.9 ms ±1% | 20.4 ms ±2% |
| Aggregate | 1.26 ms ±4% | **1.13 ms** ±6% | 2.62 ms ±5% | 1.86 ms ±1% |
| PointParallel | **1.15 µs** ±4% | 1.49 µs ±2% | 1.74 µs ±1% | 2.28 µs ±4% |
| InsertParallel/g=1 | 6.30 µs ±3% | **5.99 µs** ±1% | 7.35 µs ±5% | 7.07 µs ±10% |
| InsertParallel/g=8 | **3.18 µs** ±5% | 6.67 µs ±6% | 8.18 µs ±9% | 40.2 µs ±10% |
| InsertParallel/g=64 | **1.22 µs** ±11% | 9.82 µs ±6% | 3.41 ms ±145% | 80.5 µs ±4% |
| InsertParallelFull/g=1 | 46.1 µs ±52% | 54.9 µs ±58% | 37.3 µs ±87% | 33.6 µs ±110% |
| InsertParallelFull/g=8 | **8.94 µs** ±85% | 52.5 µs ±65% | 70.2 µs ±47% | 47.2 µs ±10% |
| InsertParallelFull/g=64 | **1.66 µs** ±1% | 112 µs ±59% | 18.6 ms ±87% | 84.9 µs ±3% |
| DirectPoint | **1.04 µs** ±2% | 3.72 µs ±6% | 5.28 µs ±5% | 4.22 µs ±1% |
| DirectReadTx | **4.91 µs** ±1% | 14.2 µs ±3% | 18.1 µs ±1% | 15.9 µs ±1% |
| DirectInsert | **6.12 µs** ±9% | 7.24 µs ±2% | 9.17 µs ±5% | 8.56 µs ±7% |
| Real/insert | 561 µs ±2% | 568 µs ±6% | 1.00 ms ±1% | 728 µs ±4% |
| Real/query | **203 µs** ±1% | 366 µs ±3% | 555 µs ±2% | 342 µs ±1% |
| Many/n=10 | **2.72 µs** ±7% | 4.91 µs ±3% | 5.31 µs ±2% | 4.43 µs ±4% |
| Many/n=100 | **19.2 µs** ±1% | 34.2 µs ±1% | 33.1 µs ±2% | 26.7 µs ±5% |
| Many/n=1000 | **189 µs** ±1% | 339 µs ±5% | 323 µs ±5% | 253 µs ±1% |
| Large/size=50k | 844 µs ±2% | 811 µs ±7% | 911 µs ±2% | 877 µs ±7% |
| Large/size=200k | 3.50 ms ±2% | 3.38 ms ±6% | 3.87 ms ±10% | 3.63 ms ±4% |
| Readers/g=2 | **7.39 ms** ±6% | 15.6 ms ±8% | 15.8 ms ±7% | 11.1 ms ±2% |
| Readers/g=4 | **4.97 ms** ±3% | 10.0 ms ±8% | 10.4 ms ±5% | 7.32 ms ±5% |
| Readers/g=8 | **4.55 ms** ±4% | 9.02 ms ±9% | 8.68 ms ±4% | 6.15 ms ±5% |
| ReadWrite | **1.60 µs** ±6% | 2.20 µs ±5% | 2.48 µs ±4% | 5.19 µs ±3% |
| Like | 4.53 ms ±1% | 4.56 ms ±4% | 11.7 ms ±3% | 9.55 ms ±5% |
| NameIndex | **1.88 µs** ±2% | 2.55 µs ±4% | 3.37 µs ±1% | 2.87 µs ±4% |
| geomean | 49.4 µs | 94.0 µs | 170 µs | 111 µs |

Rates, higher is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Large/size=50k | 5921 MB/s ±2% | 6162 MB/s ±7% | 5489 MB/s ±2% | 5701 MB/s ±7% |
| Large/size=200k | 5714 MB/s ±2% | 5926 MB/s ±6% | 5169 MB/s ±9% | 5513 MB/s ±4% |
| ReadWrite | **45167 writes/s** ±6% | 16320 writes/s ±4% | 27791 writes/s ±4% | 19736 writes/s ±2% |

Allocations per op, lower is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert | 7 | 6 | 7 | **5** |
| InsertTx | 6.50k | 6.51k | 7.50k | **4.76k** |
| Point | **15** | 19 | 31 | 18 |
| Scan | **400k** | 800k | 800k | **400k** |
| Aggregate | **1.01k** | 2.00k | 2.01k | **1.01k** |
| PointParallel | **14** | 18 | 30 | 19 |
| InsertParallel/g=1 | 6 | **5** | 6 | **5** |
| InsertParallel/g=8 | 11 | **6** | 7 | **6** |
| InsertParallel/g=64 | 11 | **6** | 20 | 8 |
| InsertParallelFull/g=1 | 6 | 5 | 6 | 5 |
| InsertParallelFull/g=8 | 10 | **6** | 7 | **6** |
| InsertParallelFull/g=64 | 11 | **6** | 77 | 8 |
| DirectPoint | **13** | 34 | 30 | 19 |
| DirectReadTx | **62** | 131 | 114 | 85 |
| DirectInsert | **7** | 8 | **7** | **7** |
| Real/insert | 4.64k | 4.65k | 5.06k | **2.96k** |
| Real/query | **4.41k** | 7.91k | 7.93k | 4.44k |
| Many/n=10 | **58** | 78 | 90 | 67 |
| Many/n=100 | **508** | 708 | 720 | 517 |
| Many/n=1000 | **5.75k** | 8.50k | 8.51k | 5.76k |
| Large/size=50k | **408** | 608 | 620 | 417 |
| Large/size=200k | **408** | 608 | 621 | 417 |
| Readers/g=2 | **400k** | 800k | 800k | **400k** |
| Readers/g=4 | **400k** | 800k | 800k | **400k** |
| Readers/g=8 | **400k** | 800k | 800k | **400k** |
| ReadWrite | **15** | 19 | 31 | 19 |
| Like | **10** | 12 | 18 | 12 |
| NameIndex | **13** | 14 | 21 | 14 |

<!-- /bench:darwin-arm64 -->

## Many writers at once

`TestContention` in `bench/contention_test.go` has 64 or 256 goroutines write at once, 30 s for each case on each driver, with `busy_timeout` 5 s for every driver, and counts the writes that got `database is locked`. A transfer is a transaction that reads two rows and updates them. Work inside a transaction is time the program spends there holding the write lock, as a program that computes something between its statements does. Each case checks that the balances still add up. `benchrun contention` runs it on every driver (see [bench/README.md](../bench/README.md)).

<!-- bench:contention-linux-amd64 -->
Commit `964ffa9`, Go 1.27.4, cgo with gcc (Ubuntu 15.2.0-16ubuntu1) 15.2.0, AMD EPYC 7B13, Linux 7.0.0-1018-gcp x86_64, GOMAXPROCS 4 of 4 threads, 2026-12-08. Load average (1, 5, 15 minutes) before: 0.24 2.32 2.96, after: 2.96 2.51 2.59.

**The slowest write** (a transaction, or an autocommit statement), and how many writes got `database is locked`, in 30 s of each:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 17.9 ms | 5.14 s | 2.73 s | 97.6 ms |
| Transactions, 64 goroutines, deferred | 803 ms, 6016243 locked | 1.28 s, 3476738 locked | 45.2 ms, 1788867 locked | 1.32 s, 2594516 locked |
| Transactions, 64 goroutines, `_txlock=immediate` | 24.5 ms | 4.83 s, 2 locked | 3.83 s | 193 ms |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 167 ms | 4.94 s, 25 locked | 5.01 s, 114 locked | 2.03 s |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 160 ms | 4.94 s, 33 locked | 5.01 s, 22 locked | 1.78 s |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 98.9 ms | 5.01 s, 277 locked | 5.02 s, 237 locked | 4.10 s |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 318 ms | 5.01 s, 269 locked | 5.04 s, 211 locked | 4.64 s |

**Writes done per second**, all goroutines together:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 325k writes/s | 48972 writes/s | 34038 writes/s | 29882 writes/s |
| Transactions, 64 goroutines, deferred | 4564 writes/s | 3694 writes/s | 1693 writes/s | 1615 writes/s |
| Transactions, 64 goroutines, `_txlock=immediate` | 19073 writes/s | 14023 writes/s | 9681 writes/s | 9491 writes/s |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 438 writes/s | 366 writes/s | 384 writes/s | 366 writes/s |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 434 writes/s | 367 writes/s | 366 writes/s | 359 writes/s |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 1757 writes/s | 747 writes/s | 740 writes/s | 1675 writes/s |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 865 writes/s | 698 writes/s | 722 writes/s | 665 writes/s |

**The largest WAL** while the case ran. A WAL that keeps growing means the checkpoints copied less than was written, and the writes have not paid for the rest yet:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 3.96 MiB | 5.69 GiB | 3.95 GiB | 3.47 GiB |
| Transactions, 64 goroutines, deferred | 128 MiB | 696 MiB | 322 MiB | 295 MiB |
| Transactions, 64 goroutines, `_txlock=immediate` | 3.93 MiB | 2.60 GiB | 1.80 GiB | 1.77 GiB |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 3.93 MiB | 70.2 MiB | 50.2 MiB | 70.7 MiB |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 3.94 MiB | 105 MiB | 79.6 MiB | 112 MiB |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 3.93 MiB | 4.17 MiB | 6.24 MiB | 3.98 MiB |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 3.93 MiB | 134 MiB | 139 MiB | 129 MiB |

<!-- /bench:contention-linux-amd64 -->

- **Deferred transactions that read before they write** fail most of the time with every driver. In WAL mode such a transaction cannot wait for the write lock: once another writer commits, the snapshot it read is old. Start them with `_txlock=immediate`.
- **With `_txlock=immediate`, or a first statement that writes,** no write of this driver got `database is locked`, and the slowest took 24.5 to 318 ms. Writers of one process wait for each other in a queue, in the order they came, so a write waits for the writes ahead of it and no more. With the other drivers they race for SQLite's lock and sleep longer and longer between tries: most writes get through fast, and a few lose again and again until the busy timeout. mattn had writes fail that way in every such case, and modernc in all but one, while most writes waited a few milliseconds. ncruces had none.
- **The waits are spread evenly**, so the median is longer with this driver where writers queue: with 2 ms of work in each transaction, 146 ms against 5.2 to 6.8 ms with mattn and modernc, and the 99th percentile 160 ms against 2.3 to 2.5 s.
- **Writes per second** are 18 to 36% higher than mattn's in transactions, 2.4 times with `synchronous=FULL`, and 6.6 times for autocommit inserts, which group commit merges.
- **The WAL of the other drivers grew to gigabytes** in 30 s on this machine: 5.69 GiB for mattn with autocommit inserts and 2.60 GiB with `_txlock=immediate`, 1.77 to 3.95 GiB for modernc and ncruces. SQLite starts the WAL over only at a moment when no connection reads it, and their 64 writers are all inside SQLite, in a transaction or retrying in the busy handler, so that moment does not come. Nothing is lost, but the file keeps its disk space after the load stops. After 30 s of such inserts and a crash, the first read of mattn's database took 2.2 s with the WAL in the page cache and 33 s without, modernc's 1.7 s and 19 s, against 2.3 ms and 63 ms for this driver (`TestReopenAfterCrash`, see [bench/README.md](../bench/README.md)). This driver queues its writers before they enter SQLite and starts the WAL over each 1000 frames: it stayed under 4 MiB, and reached 128 MiB with deferred transactions, whose 64 overlapping reads keep every reader slot of SQLite taken and so can hold off the start over at the 64 MiB limit (see [architecture.md](architecture.md#a-limit-on-the-length-of-the-wal)). On an Apple M4 with 10 cores mattn's WAL stayed at 12 MiB, so how far it grows depends on the machine.

### On Windows

The same test on GitHub's Windows runners, `windows-2025` (x64) and `windows-11-arm` (Arm), every driver on one runner per architecture, run by the `bench-windows` workflow (see [bench/README.md](../bench/README.md)). mattn's cgo is built with the runner's MinGW gcc on x64 and with llvm-mingw on Arm, because the gcc of the Arm runner builds only x86-64. On x64 the databases are on the runner's work disk: on its system disk a flush waited seconds at some minutes of a job, which fell on whichever driver ran then. These runners are shared virtual machines, so their times move more from run to run than those of the linux machine above. The counts of `database is locked` are the part to read.

<!-- bench:contention-windows-amd64 -->
Commit `d75c3b2`, Go 1.27.4, cgo with gcc (x86_64-posix-seh-rev1, Built by MinGW-Builds project) 15.2.0, INTEL(R) XEON(R) PLATINUM 8573C, Windows 10.0.26100.33828 amd64, GOMAXPROCS 4 of 4 threads, 2026-12-01.

**The slowest write** (a transaction, or an autocommit statement), and how many writes got `database is locked`, in 30 s of each:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 394 ms | 5.62 s, 19 locked | 5.21 s, 35 locked | 184 ms |
| Transactions, 64 goroutines, deferred | 796 ms, 4002092 locked | 1.99 s, 2332760 locked | 76.4 ms, 403372 locked | 945 ms, 2359655 locked |
| Transactions, 64 goroutines, `_txlock=immediate` | 35.0 ms | 5.50 s, 107 locked | 5.02 s, 103 locked | 1.03 s |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 180 ms | 5.52 s, 292 locked | 5.03 s, 322 locked | 4.45 s, 4 locked |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 206 ms | 5.53 s, 260 locked | 5.02 s, 301 locked | 4.73 s |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 134 ms | 5.50 s, 199 locked | 5.02 s, 269 locked | 1.36 s |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 434 ms | 5.58 s, 1193 locked | 5.02 s, 1205 locked | 4.90 s, 14 locked |

**Writes done per second**, all goroutines together:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 253k writes/s | 41790 writes/s | 38171 writes/s | 25587 writes/s |
| Transactions, 64 goroutines, deferred | 2827 writes/s | 4299 writes/s | 1711 writes/s | 1668 writes/s |
| Transactions, 64 goroutines, `_txlock=immediate` | 10834 writes/s | 14911 writes/s | 13228 writes/s | 12038 writes/s |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 398 writes/s | 396 writes/s | 414 writes/s | 439 writes/s |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 389 writes/s | 394 writes/s | 413 writes/s | 435 writes/s |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 2597 writes/s | 3546 writes/s | 3165 writes/s | 2650 writes/s |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 641 writes/s | 634 writes/s | 742 writes/s | 711 writes/s |

**The largest WAL** while the case ran. A WAL that keeps growing means the checkpoints copied less than was written, and the writes have not paid for the rest yet:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 3.96 MiB | 14.0 MiB | 14.4 MiB | 29.0 MiB |
| Transactions, 64 goroutines, deferred | 224 MiB | 779 MiB | 322 MiB | 313 MiB |
| Transactions, 64 goroutines, `_txlock=immediate` | 3.93 MiB | 7.51 MiB | 7.58 MiB | 7.07 MiB |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 3.93 MiB | 3.98 MiB | 4.16 MiB | 4.18 MiB |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 3.94 MiB | 4.02 MiB | 4.04 MiB | 5.73 MiB |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 3.93 MiB | 3.94 MiB | 3.95 MiB | 4.17 MiB |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 3.93 MiB | 4.04 MiB | 4.05 MiB | 4.83 MiB |

<!-- /bench:contention-windows-amd64 -->

<!-- bench:contention-windows-arm64 -->
Commit `d75c3b2`, Go 1.27.4, cgo with clang version 23.1.5 (https://github.com/llvm/llvm-project.git 392dfff97d29b59d77e5cac6d4b6ef2585fe7117), Cobalt 100, Windows 10.0.26200.9974 arm64, GOMAXPROCS 4 of 4 threads, 2026-12-01.

**The slowest write** (a transaction, or an autocommit statement), and how many writes got `database is locked`, in 30 s of each:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 36.2 ms | 5.49 s, 6 locked | 5.05 s, 4 locked | 161 ms |
| Transactions, 64 goroutines, deferred | 1.41 s, 4493488 locked | 1.87 s, 2914808 locked | 20.8 ms, 508268 locked | 1.41 s, 3246278 locked |
| Transactions, 64 goroutines, `_txlock=immediate` | 162 ms | 5.52 s, 145 locked | 5.02 s, 111 locked | 728 ms |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 172 ms | 5.59 s, 233 locked | 5.02 s, 336 locked | 5.00 s, 209 locked |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 172 ms | 5.57 s, 243 locked | 5.03 s, 331 locked | 4.97 s, 209 locked |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 50.1 ms | 5.54 s, 228 locked | 5.02 s, 91 locked | 850 ms |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 412 ms | 5.62 s, 1048 locked | 5.02 s, 1222 locked | 4.41 s |

**Writes done per second**, all goroutines together:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 274k writes/s | 40096 writes/s | 33214 writes/s | 18597 writes/s |
| Transactions, 64 goroutines, deferred | 1408 writes/s | 4643 writes/s | 2266 writes/s | 1196 writes/s |
| Transactions, 64 goroutines, `_txlock=immediate` | 9636 writes/s | 13784 writes/s | 10720 writes/s | 10333 writes/s |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 405 writes/s | 404 writes/s | 422 writes/s | 400 writes/s |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 402 writes/s | 400 writes/s | 421 writes/s | 399 writes/s |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 2883 writes/s | 3458 writes/s | 2922 writes/s | 2749 writes/s |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 660 writes/s | 663 writes/s | 798 writes/s | 687 writes/s |

**The largest WAL** while the case ran. A WAL that keeps growing means the checkpoints copied less than was written, and the writes have not paid for the rest yet:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 3.95 MiB | 12.2 MiB | 12.5 MiB | 25.8 MiB |
| Transactions, 64 goroutines, deferred | 143 MiB | 844 MiB | 426 MiB | 218 MiB |
| Transactions, 64 goroutines, `_txlock=immediate` | 3.93 MiB | 8.94 MiB | 5.25 MiB | 6.37 MiB |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 3.93 MiB | 3.96 MiB | 3.96 MiB | 4.00 MiB |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 3.94 MiB | 3.98 MiB | 4.01 MiB | 4.58 MiB |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 3.93 MiB | 3.94 MiB | 3.99 MiB | 4.66 MiB |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 3.93 MiB | 3.98 MiB | 4.10 MiB | 5.87 MiB |

<!-- /bench:contention-windows-arm64 -->

- **With `_txlock=immediate`, or a first statement that writes,** no write of this driver got `database is locked` on x64 or on Arm, and the slowest took 35.0 to 434 ms. mattn and modernc had writes fail that way in every such case, ncruces in three: with 256 goroutines on x64 (14), and with 2 ms of work in each transaction (4 on x64, 209 in each of the two cases on Arm).
- **Short transactions are slower than mattn's on Windows.** With `_txlock=immediate` and nothing done inside, this driver does 10834 a second on x64 and 9636 on Arm, mattn 14911 and 13784, where on linux this driver does more than mattn (17924 against 13353). This driver's writers take the lock in turn, so almost every transaction runs on a connection that did not make the last commit, and SQLite drops that connection's page cache and reads the pages again, which costs more on Windows than on linux. With mattn the connection that just committed goes again while the others sleep in SQLite's busy handler, so its cache stays warm, and 107 of its writes on x64 and 145 on Arm got `database is locked`. With 1 or 2 ms of work in each transaction the drivers are even: 389 to 641 writes a second for this driver against 394 to 634 for mattn on x64, and 402 to 660 against 400 to 663 on Arm.
- **Autocommit inserts**, which group commit merges, are still the most: 253k a second on x64 and 274k on Arm, against 41790 and 40096 for mattn.
- **The WAL of the other drivers** reached 12.2 to 29.0 MiB in the insert case, against 4 MiB for this driver: the disks of these runners were fast in this run, and on the linux machine above the same case reached gigabytes. With deferred transactions this driver's reached 224 MiB on x64 and 143 MiB on Arm, the others' 218 to 844 MiB (see [wal-growth.md](wal-growth.md)).

## Replication

[Replication](replication.md) copies each commit inside the program, so it costs CPU in the program's process. `BenchmarkGroupCommit` in `replica` inserts one row per call from 8 or 64 goroutines at once (WAL, `synchronous=NORMAL`), with replication off and on. The store is a MinIO on another core of the same machine, so that its work does not fall on the benchmark's, as a store on another machine's would not.

Go 1.27.4, AMD EPYC 7B13 (4 cores, no SMT), Linux 7.0.0-1017-gcp. The one-core run is of commit `a3d6bc1` on 2026-12-02, load average 0.00 before and 1.22 after. The three-core run is of commit `8671819` on 2026-11-20, 0.00 before and 2.42 after. 6 runs each, compared with benchstat (`~` is no difference it can tell from noise). The raw output is in [bench/published/replica/](../bench/published/replica/).

One core (`GOMAXPROCS=1` on core 0, MinIO on core 3):

```
              replica off    replica on
g=8           23.82µ ± 2%    24.15µ ± 1%   +1.39% (p=0.002 n=6)
g=64          22.08µ ± 1%    23.13µ ± 0%   +4.78% (p=0.002 n=6)
geomean       22.93µ         23.64µ        +3.07%
```

Three cores (`GOMAXPROCS=3` on cores 0 to 2, MinIO on core 3):

```
              replica off    replica on
g=8           12.20µ ±  2%   12.33µ ±  2%        ~ (p=0.180 n=6)
g=64           4.154µ ± 4%    4.098µ ± 10%       ~ (p=0.937 n=6)
geomean        7.118µ         7.107µ        -0.15%
```

So an insert costs about 5% more with replication on, and on three cores no difference shows. Run it with a MinIO binary, pinned away from the benchmark (on linux, `MINIO` can name a script that runs `taskset -c 3 minio "$@"`, and the test runs under `taskset -c 0`):

```sh
MINIO=<minio> go test ./replica -run '^$' -bench GroupCommit -benchtime 3s -count 6
```

## Against SQLite in C

The same SQLite 3.54.1 with the options of `engine/sqlite.c`, built by clang `-O2` into a C program that calls the C API itself. The workloads and the four columns are in [bench/README.md](../bench/README.md#against-sqlite-in-c). In short: SQLite(C) and liustack/sqlite(direct) prepare each statement once and run it again and again, calling the C API or the driver itself. The two columns (database/sql) read and write as a program would: a `*sql.Conn` for each reader with `QueryRowContext`, and `db.Exec` for each write. mattn runs SQLite's C through cgo.

### linux/amd64

<!-- bench:native-linux-amd64 -->
Commit `964ffa9`, Go 1.27.4, clang version 22.1.8 (https://github.com/llvm/llvm-project ca7933e47d3a3451d81e72ac174dcb5aa28b59d1), AMD EPYC 7B13, Linux 7.0.0-1018-gcp x86_64, GOMAXPROCS 4 of 4 threads, 2026-12-08. The median of 10 runs, ± is its 95% confidence interval. Load average (1, 5, 15 minutes) before: 0.28 1.34 1.36, after: 5.92 4.43 3.65.

**How fast the engine computes.** The time each job takes on one connection to `:memory:`, lower is better. The last column is how much longer liustack/sqlite takes than C:

| Benchmark | SQLite(C) | liustack/sqlite | slower than C |
| :-- | --: | --: | --: |
| Insert 1M rows in one statement | **462 ms** ±2% | 508 ms ±1% | +10% |
| Index 1M texts | **391 ms** ±0% | 397 ms ±0% | +2% |
| Sort 1M texts | **3.89 s** ±2% | 4.46 s ±1% | +15% |
| Average 1M rows in 1000 groups | **312 ms** ±1% | 376 ms ±2% | +20% |
| Join 300k rows to a table of 1M on its key | **75.8 ms** ±1% | 86.8 ms ±3% | +14% |
| Recursive CTE of 2M steps | 455 ms ±1% | 473 ms ±3% | +4% |
| LIKE and string functions on 1M texts | **84.7 ms** ±1% | 88.4 ms ±1% | +4% |
| Build and read 300k JSON objects | **417 ms** ±1% | 492 ms ±0% | +18% |
| sqrt, sin, log and pow of 1M numbers | **161 ms** ±3% | 196 ms ±1% | +21% |
| 4 FTS5 searches in 200k documents | **2.92 ms** ±1% | 3.38 ms ±2% | +16% |
| geomean | 204 ms | 229 ms | +12% |

**Throughput.** Reads or writes done per second by all threads together, on a file of 100k rows in WAL mode, higher is better:

| Benchmark | SQLite(C) | liustack/sqlite(direct) | liustack/sqlite(database/sql) | mattn(database/sql) |
| :-- | --: | --: | --: | --: |
| 1 thread, each reads one row by key | 195k reads/s ±0% | **371k reads/s** ±2% | 289k reads/s ±2% | 104k reads/s ±2% |
| 8 threads, each reads one row by key | 1184k reads/s ±4% | **1308k reads/s** ±1% | 993k reads/s ±5% | 439k reads/s ±2% |
| 64 threads, each reads one row by key | 1145k reads/s ±7% | **1311k reads/s** ±3% | 947k reads/s ±2% | 442k reads/s ±2% |
| 1 thread, each reads one row by key, whole file in cache | 244k reads/s ±1% | **755k reads/s** ±4% | 487k reads/s ±4% | 116k reads/s ±2% |
| 8 threads, each reads one row by key, whole file in cache | 1576k reads/s ±4% | **2411k reads/s** ±3% | 1515k reads/s ±5% | 462k reads/s ±2% |
| 64 threads, each reads one row by key, whole file in cache | 1411k reads/s ±7% | **2149k reads/s** ±2% | 1317k reads/s ±5% | 336k reads/s ±4% |
| 8 threads read as above while 8 others write | 1010k reads/s ±4% | 1022k reads/s ±3% | 650k reads/s ±3% | 168k reads/s ±2% |
| 8 threads, each inserts one row, while 8 others read | 2658 writes/s ±36% | 18123 writes/s ±20% | **28051 writes/s** ±7% | 15004 writes/s ±5% |
| 64 threads, each inserts one row, `synchronous=FULL` | 792 writes/s ±3% | 54854 writes/s ±4% | 54632 writes/s ±5% | 818 writes/s ±4% |

<!-- /bench:native-linux-amd64 -->

### darwin/arm64

<!-- bench:native-darwin-arm64 -->
Commit `0ac77f8`, Go 1.27.2, Homebrew clang version 22.1.8, Apple M4, Darwin 24.3.0 arm64, GOMAXPROCS 10 of 10 threads, 2026-12-06. The median of 10 runs, ± is its 95% confidence interval. Load average (1, 5, 15 minutes) before: 1.38 1.52 1.62, after: 11.38 8.43 6.57.

**How fast the engine computes.** The time each job takes on one connection to `:memory:`, lower is better. The last column is how much longer liustack/sqlite takes than C:

| Benchmark | SQLite(C) | liustack/sqlite | slower than C |
| :-- | --: | --: | --: |
| Insert 1M rows in one statement | **190 ms** ±4% | 242 ms ±4% | +27% |
| Index 1M texts | 209 ms ±4% | 213 ms ±3% | +2% |
| Sort 1M texts | **1.56 s** ±3% | 1.74 s ±5% | +12% |
| Average 1M rows in 1000 groups | **148 ms** ±2% | 195 ms ±2% | +31% |
| Join 300k rows to a table of 1M on its key | **36.0 ms** ±1% | 46.4 ms ±1% | +29% |
| Recursive CTE of 2M steps | **199 ms** ±2% | 242 ms ±1% | +21% |
| LIKE and string functions on 1M texts | 46.7 ms ±2% | 47.9 ms ±1% | +3% |
| Build and read 300k JSON objects | **210 ms** ±1% | 231 ms ±0% | +10% |
| sqrt, sin, log and pow of 1M numbers | **67.2 ms** ±1% | 89.0 ms ±1% | +32% |
| 4 FTS5 searches in 200k documents | **1.26 ms** ±2% | 1.84 ms ±1% | +46% |
| geomean | 94.1 ms | 113 ms | +21% |

**Throughput.** Reads or writes done per second by all threads together, on a file of 100k rows in WAL mode, higher is better:

| Benchmark | SQLite(C) | liustack/sqlite(direct) | liustack/sqlite(database/sql) | mattn(database/sql) |
| :-- | --: | --: | --: | --: |
| 1 thread, each reads one row by key | 673k reads/s ±5% | **1032k reads/s** ±7% | 821k reads/s ±7% | 329k reads/s ±8% |
| 8 threads, each reads one row by key | 917k reads/s ±2% | **1672k reads/s** ±4% | 1516k reads/s ±3% | 773k reads/s ±12% |
| 64 threads, each reads one row by key | 775k reads/s ±6% | **1565k reads/s** ±3% | 1361k reads/s ±7% | 670k reads/s ±9% |
| 1 thread, each reads one row by key, whole file in cache | 889k reads/s ±2% | **2051k reads/s** ±2% | 1438k reads/s ±1% | 394k reads/s ±3% |
| 8 threads, each reads one row by key, whole file in cache | 1416k reads/s ±8% | **3909k reads/s** ±2% | 3031k reads/s ±8% | 879k reads/s ±11% |
| 64 threads, each reads one row by key, whole file in cache | 1183k reads/s ±5% | **3180k reads/s** ±6% | 2562k reads/s ±7% | 749k reads/s ±10% |
| 8 threads read as above while 8 others write | 594k reads/s ±6% | 608k reads/s ±3% | 565k reads/s ±5% | 315k reads/s ±7% |
| 8 threads, each inserts one row, while 8 others read | 18017 writes/s ±3% | 79068 writes/s ±4% | 74260 writes/s ±8% | 18199 writes/s ±5% |
| 64 threads, each inserts one row, `synchronous=FULL` | 31494 writes/s ±16% | 557k writes/s ±2% | 546k writes/s ±3% | 40805 writes/s ±7% |

<!-- /bench:native-darwin-arm64 -->

What the tables show:

- **Work inside the engine** takes up to 21% longer than in C on linux and up to 46% on darwin, 12% and 21% in the geometric mean, and within 4% of C for an index build or `LIKE`: the Go assembly the C becomes is close to, but not as good as, what clang makes for the machine. The engine also uses musl's string and math functions, the math ones built without fused multiply-add so that every target gives the same bits, where the C program uses the system's.
- **One reader** is faster than in C: liustack/sqlite(direct) reads 1.5 to 3.1 times as many rows a second. In C each read takes the WAL read lock with `fcntl` and gives it back with another, unless another connection of the process holds it. liustack/sqlite keeps the lock about a millisecond after the last reader leaves, so the next read makes no system call (see `internal/vfs`). A system call costs most on the linux VM.
- **Many readers** on linux read more rows than in C: liustack/sqlite(direct) reads 1.1 to 1.5 times as many. C's readers share the lock without system calls too, so part of the lead of one reader is gone. On darwin it stays further ahead, at 1.8 to 2.8 times: there C's readers spend about half their time waiting on the pthread mutex that guards the WAL locks of the process, which macOS puts to sleep in the kernel when threads contend for it. liustack/sqlite's readers join a lock the process holds with one atomic step, and wait for no mutex.
- **Through `database/sql`** a read takes 10 to 64% more time than liustack/sqlite(direct): that is the work of `database/sql` itself, and with 8 readers or more on linux it leaves liustack/sqlite at 83 to 96% of C. mattn pays the same and a cgo call on top. The connection keeps the statement of a read query, so the query is not prepared again each time (see [docs/architecture.md](architecture.md#statements-kept-for-queries)). A `*sql.Stmt` would take the lock of the `*sql.DB` on every query, even one prepared on a `*sql.Conn`, which is why the benchmark uses none.
- **Readers next to writers** read about as many rows as C's when they call liustack/sqlite directly (101% on linux, where the two intervals overlap, and 102% on darwin), and through `database/sql` 64% on linux and 95% on darwin. The writers beside them insert 6.8 to 11 times as many rows as C's on linux and 4.1 to 4.4 times on darwin. The more the writers commit, the less the readers read, with any driver: a reader that sees a new commit drops the pages it holds and reads them again (see [busy-cores.md](busy-cores.md#6-how-to-measure-it)). mattn, through `database/sql` too, inserts about half as many rows on linux and reads about a quarter as many.
- **Writes** are where group commit shows: one commit carries many inserts, so with 64 writers and `synchronous=FULL`, where each of C's writers waits for its own fsync, liustack/sqlite inserts 17 to 69 times as many rows. Next to readers it inserts 4.1 to 11 times as many as C.

## What the numbers say

- **Reads** are faster than with cgo: one row by key in about half the time (3.83 µs against 7.13 to 9.27 µs on linux), 100k rows in 34 ms against 55 to 80 ms, a user with its 400 comments in 481 µs against 828 µs to 1.13 ms. A call into the engine is a plain Go call, with no cgo crossing, and a read transaction takes no lock in the kernel when another read of the process is running or just ended (see `internal/vfs`).
- **Many writers** are where group commit shows: from 8 writers up, one commit carries many inserts. At 64 writers an insert costs 3.56 µs against 22.5 to 29.5 µs with the other drivers (4 threads). With `synchronous=FULL` the gap grows with the cost of a commit: at 64 writers an insert costs 31.6 µs against 1.47 to 32.0 ms. On the Mac, modernc at 64 writers spends its time in SQLite's busy handler, whose sleeps grow the longer a writer waits. When one file's writes are not enough, [scaling.md](scaling.md) has what limits them and what several files give.
- **Readers next to a writer** (ReadWrite, 4 threads): this driver serves the readers fastest (2.65 µs a read against 4.55 to 7.24 µs) and its writer writes the most (39.1k writes a second, against 26.6k with ncruces and 15.1k with mattn).
- **One writer** (Insert) is close to mattn on both machines. The time goes to the WAL write and the locks SQLite's protocol asks for, the same system calls for every driver.
- **Join and group** (Aggregate), which is all work inside the engine, takes as long as with cgo on linux and 12% longer on darwin: the engine is the same C, compiled by LLVM, and the Go assembly it becomes is close to, but not as good as, what clang makes for the machine.
- **Large text values** are read 11% slower than with mattn on linux (100 rows of 200 KB in 9.22 ms against 8.34 ms) and about as fast as with modernc and ncruces. On darwin mattn reads them 4% faster, and this driver is as fast as ncruces and faster than modernc.
- **Allocations**: a number is copied straight into the `Scan` destination (`driver.RowsColumnScanner`, Go 1.27), without boxing it in an interface, so a scan allocates half as often as with mattn and modernc.
- **Against SQLite in C**, work inside the engine takes 12% (linux) and 21% (darwin) longer in the geometric mean. One reader is faster than C, as a read makes no system call for its lock. Many readers on linux read more rows than C's calling liustack/sqlite directly, and 83 to 96% through `database/sql`. With group commit, 64 writers insert 17 to 69 times as many rows. Readers next to writers on linux read 101% of C's rows calling liustack/sqlite directly and 64% through `database/sql`, with writers that insert 6.8 to 11 times as many.
- **Point on linux** includes one `fstat` per query, for every driver: when the WAL is empty, as it is in a fresh copy of the fixture, SQLite reads the size of the database file at the start of each read. A system call costs about 0.8 µs on this VM, which is most of the gap between linux and darwin in that row.

## Running them again

`make bench` on a quiet machine, `benchrun publish` to make a set of `bench/published/`, then `make bench-docs` to write the tables. The steps and the options are in [bench/README.md](../bench/README.md). On a shared machine, pin the single-thread runs to one core (`taskset`, `GOMAXPROCS=1`) and take the parallel runs only when nothing else runs.
