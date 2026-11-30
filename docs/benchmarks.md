---
summary: 'How fast the driver is against mattn/go-sqlite3 (cgo), modernc.org/sqlite and ncruces/go-sqlite3, on linux/amd64 and darwin/arm64, how many writes get database is locked when many write at once (on linux and on Windows x64 and Arm), against SQLite in C, what replication costs, and how the numbers were taken'
read_when:
  - Asked how fast the driver is, or how it compares with other drivers
  - Changing something on the path of a query or a commit, to measure it again
  - Publishing numbers
audience: users
---

# Benchmarks

English · [简体中文](benchmarks.zh-CN.md)

The workloads, the settings and how to run them are in [bench/README.md](../bench/README.md). In short: WAL, `synchronous=NORMAL` (`InsertParallelFull`: `FULL`), one `*sql.DB` per benchmark, a file of its own each time, the same settings checked on every driver. Several workloads follow [cvilsmeier/go-sqlite-bench](https://github.com/cvilsmeier/go-sqlite-bench), and every workload checks what it reads. The drivers took turns, one run of every benchmark each, each round starting with the next driver, so that other load on the machine fell on all of them alike. Each cell is the median of the rounds and `±` its 95% confidence interval. The best of a row is in bold when its interval overlaps no other driver's. The tables are written by `bench/cmd/benchrun` from `bench/published/`, never by hand.

| Driver | Version | Built with |
| --- | --- | --- |
| this driver | the commit of each section | C compiled to Go assembly, `CGO_ENABLED=0` |
| mattn/go-sqlite3 | v1.14.52 | cgo |
| modernc.org/sqlite | v1.61.1 | C translated to Go |
| ncruces/go-sqlite3 | v0.36.0 | SQLite as wasm, translated to Go by wasm2go |

## linux/amd64

A Google Cloud VM (t2d-standard-4), AMD EPYC 7B13, 4 cores with one thread each. System calls are slow on it (`getppid` takes 415 ns), so everything that locks or writes a file costs more than on a desktop. The disk is a persistent disk of the VM: a commit with its fsync takes about 1.2 to 1.3 ms.

### One thread

`GOMAXPROCS=1`, pinned to one core. The goroutines of the parallel workloads take turns on it.

<!-- bench:linux-amd64-1thread -->
Commit `0d24c63`, Go 1.27.4, AMD EPYC 7B13, Linux 7.0.0-1017-gcp x86_64, GOMAXPROCS 1 of 1 threads, 2026-11-29. The median of 6 runs, ± is its 95% confidence interval. Load average (1, 5, 15 minutes) before: 0.00 0.01 0.04, after: 1.10 1.15 0.81.

Time per op, lower is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert | 22.9 µs ±3% | 23.5 µs ±3% | 26.9 µs ±2% | 24.6 µs ±2% |
| InsertTx | **1.45 ms** ±1% | 1.67 ms ±1% | 2.21 ms ±1% | 1.88 ms ±2% |
| Point | **3.83 µs** ±1% | 7.45 µs ±2% | 9.39 µs ±1% | 7.23 µs ±1% |
| Scan | **35.6 ms** ±1% | 83.3 ms ±3% | 79.1 ms ±1% | 54.6 ms ±0% |
| Aggregate | 2.84 ms ±5% | 2.87 ms ±1% | 4.99 ms ±1% | 4.82 ms ±2% |
| PointParallel | **3.79 µs** ±2% | 7.42 µs ±1% | 9.33 µs ±1% | 7.22 µs ±1% |
| InsertParallel/g=1 | 22.7 µs ±5% | 23.4 µs ±2% | 26.8 µs ±2% | 24.6 µs ±1% |
| InsertParallel/g=8 | 23.1 µs ±1% | **20.9 µs** ±7% | 26.7 µs ±3% | 24.3 µs ±3% |
| InsertParallel/g=64 | 21.1 µs ±1% | 22.2 µs ±10% | 30.6 µs ±12% | 29.9 µs ±5% |
| InsertParallelFull/g=1 | 1.31 ms ±6% | 1.33 ms ±4% | 1.31 ms ±3% | 1.30 ms ±4% |
| InsertParallelFull/g=8 | **337 µs** ±5% | 2.97 ms ±23% | 3.01 ms ±28% | 1.29 ms ±3% |
| InsertParallelFull/g=64 | **31.1 µs** ±10% | 4.77 ms ±25% | 6.27 ms ±152% | 1.48 ms ±5% |
| Real/insert | **1.59 ms** ±1% | 1.80 ms ±2% | 2.27 ms ±1% | 2.11 ms ±1% |
| Real/query | **518 µs** ±4% | 897 µs ±1% | 1.13 ms ±1% | 826 µs ±0% |
| Many/n=10 | **8.83 µs** ±1% | 17.3 µs ±2% | 18.1 µs ±1% | 14.3 µs ±1% |
| Many/n=100 | **58.8 µs** ±0% | 115 µs ±3% | 106 µs ±1% | 81.0 µs ±1% |
| Many/n=1000 | **574 µs** ±1% | 1.10 ms ±3% | 976 µs ±1% | 766 µs ±1% |
| Large/size=50k | 2.22 ms ±12% | **2.04 ms** ±3% | 2.42 ms ±2% | 2.34 ms ±2% |
| Large/size=200k | 8.97 ms ±5% | **8.13 ms** ±3% | 9.31 ms ±3% | 9.30 ms ±2% |
| Readers/g=2 | **35.3 ms** ±2% | 86.0 ms ±2% | 79.2 ms ±2% | 55.2 ms ±1% |
| Readers/g=4 | **35.3 ms** ±1% | 86.7 ms ±2% | 79.8 ms ±1% | 55.3 ms ±1% |
| Readers/g=8 | **35.5 ms** ±1% | 87.0 ms ±1% | 80.8 ms ±1% | 55.8 ms ±1% |
| ReadWrite | **2.75 µs** ±2% | 4.45 µs ±8% | 6.41 µs ±18% | 8.42 µs ±3% |
| geomean | 321 µs | 622 µs | 711 µs | 556 µs |

Rates, higher is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Large/size=50k | 2253 MB/s ±11% | **2453 MB/s** ±3% | 2066 MB/s ±2% | 2137 MB/s ±2% |
| Large/size=200k | 2229 MB/s ±5% | **2462 MB/s** ±3% | 2148 MB/s ±3% | 2151 MB/s ±2% |
| ReadWrite | 6016 writes/s ±19% | 4311 writes/s ±33% | 6782 writes/s ±34% | 5085 writes/s ±12% |

Allocations per op, lower is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert | 6 | 6 | 7 | **5** |
| InsertTx | 6.50k | 6.51k | 7.50k | **4.76k** |
| Point | **15** | 19 | 31 | 18 |
| Scan | **400k** | 800k | 800k | **400k** |
| Aggregate | **1.01k** | 2.00k | 2.01k | **1.01k** |
| PointParallel | **14** | 18 | 30 | 18 |
| InsertParallel/g=1 | **5** | **5** | 6 | **5** |
| InsertParallel/g=8 | **6** | **6** | 7 | **6** |
| InsertParallel/g=64 | **6** | **6** | 7 | 7 |
| InsertParallelFull/g=1 | **5** | **5** | 6 | **5** |
| InsertParallelFull/g=8 | 10 | **6** | 7 | 16 |
| InsertParallelFull/g=64 | **11** | 21 | 28 | 110 |
| Real/insert | 4.63k | 4.63k | 5.04k | **2.95k** |
| Real/query | **4.44k** | 7.90k | 7.93k | **4.44k** |
| Many/n=10 | **58** | 78 | 90 | 67 |
| Many/n=100 | **508** | 708 | 720 | 517 |
| Many/n=1000 | **5.75k** | 8.50k | 8.51k | 5.76k |
| Large/size=50k | **408** | 608 | 620 | 417 |
| Large/size=200k | **408** | 608 | 620 | 417 |
| Readers/g=2 | **400k** | 800k | 800k | **400k** |
| Readers/g=4 | **400k** | 800k | 800k | **400k** |
| Readers/g=8 | **400k** | 800k | 800k | **400k** |
| ReadWrite | **15** | 19 | 31 | 19 |

<!-- /bench:linux-amd64-1thread -->

### All 4 cores

Nothing else running on the machine. Only the workloads that use several goroutines.

<!-- bench:linux-amd64-4threads -->
Commit `0d24c63`, Go 1.27.4, AMD EPYC 7B13, Linux 7.0.0-1017-gcp x86_64, GOMAXPROCS 4 of 4 threads, 2026-11-29. The median of 6 runs, ± is its 95% confidence interval. Load average (1, 5, 15 minutes) before: 0.13 0.06 0.90, after: 2.49 2.01 1.55.

Time per op, lower is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| PointParallel | **1.51 µs** ±10% | 2.64 µs ±15% | 3.72 µs ±8% | 2.51 µs ±14% |
| InsertParallel/g=1 | 23.1 µs ±1% | 22.9 µs ±5% | 25.4 µs ±2% | 23.5 µs ±2% |
| InsertParallel/g=8 | **10.4 µs** ±3% | 20.6 µs ±12% | 25.9 µs ±5% | 24.0 µs ±1% |
| InsertParallel/g=64 | **3.36 µs** ±6% | 22.6 µs ±5% | 30.5 µs ±5% | 29.2 µs ±3% |
| InsertParallelFull/g=1 | 1.29 ms ±12% | 1.27 ms ±4% | 1.28 ms ±6% | 1.28 ms ±6% |
| InsertParallelFull/g=8 | **325 µs** ±12% | 2.13 ms ±105% | 1.81 ms ±63% | 1.31 ms ±2% |
| InsertParallelFull/g=64 | **28.5 µs** ±9% | 24.9 ms ±22% | 19.5 ms ±67% | 1.38 ms ±6% |
| Readers/g=2 | **16.9 ms** ±3% | 40.3 ms ±1% | 38.4 ms ±3% | 27.9 ms ±0% |
| Readers/g=4 | **9.43 ms** ±6% | 22.3 ms ±5% | 21.3 ms ±6% | 14.7 ms ±3% |
| Readers/g=8 | **9.11 ms** ±4% | 21.5 ms ±2% | 20.4 ms ±7% | 15.1 ms ±2% |
| ReadWrite | **2.60 µs** ±9% | 4.03 µs ±17% | 7.10 µs ±26% | 4.26 µs ±14% |
| geomean | 117 µs | 449 µs | 491 µs | 310 µs |

Rates, higher is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| ReadWrite | **41029 writes/s** ±3% | 15277 writes/s ±5% | 4609 writes/s ±13% | 26558 writes/s ±2% |

Allocations per op, lower is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| PointParallel | **14** | 18 | 30 | 19 |
| InsertParallel/g=1 | **5** | **5** | 6 | **5** |
| InsertParallel/g=8 | 10 | **6** | 7 | **6** |
| InsertParallel/g=64 | 11 | **6** | 7 | 8 |
| InsertParallelFull/g=1 | **5** | **5** | 6 | **5** |
| InsertParallelFull/g=8 | 10 | **6** | 7 | 15 |
| InsertParallelFull/g=64 | **11** | 44 | 54 | 97 |
| Readers/g=2 | **400k** | 800k | 800k | **400k** |
| Readers/g=4 | **400k** | 800k | 800k | **400k** |
| Readers/g=8 | **400k** | 800k | 800k | **400k** |
| ReadWrite | **15** | 19 | 31 | 19 |

<!-- /bench:linux-amd64-4threads -->

## darwin/arm64

<!-- bench:darwin-arm64 -->
Commit `0d24c63`, Go 1.27.2, Apple M4, Darwin 24.3.0 arm64, GOMAXPROCS 10 of 10 threads, 2026-11-29. The median of 10 runs, ± is its 95% confidence interval. Load average (1, 5, 15 minutes) before: 4.05 3.74 3.43, after: 4.51 3.60 3.37.

Time per op, lower is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert | 6.02 µs ±1% | 6.01 µs ±3% | 7.29 µs ±1% | 6.94 µs ±4% |
| InsertTx | **472 µs** ±2% | 548 µs ±1% | 731 µs ±1% | 588 µs ±5% |
| Point | **1.11 µs** ±2% | 1.94 µs ±1% | 2.78 µs ±2% | 2.03 µs ±1% |
| Scan | **13.8 ms** ±2% | 29.9 ms ±2% | 30.0 ms ±2% | 20.4 ms ±0% |
| Aggregate | 1.26 ms ±1% | **1.14 ms** ±2% | 2.67 ms ±3% | 1.85 ms ±1% |
| PointParallel | **1.15 µs** ±5% | 1.51 µs ±3% | 1.75 µs ±2% | 2.31 µs ±3% |
| InsertParallel/g=1 | 6.09 µs ±6% | 6.03 µs ±3% | 7.39 µs ±1% | 7.01 µs ±2% |
| InsertParallel/g=8 | **3.04 µs** ±4% | 6.87 µs ±4% | 8.07 µs ±4% | 40.5 µs ±7% |
| InsertParallel/g=64 | **1.16 µs** ±6% | 9.68 µs ±14% | 9.70 ms ±72% | 81.7 µs ±6% |
| InsertParallelFull/g=1 | 44.7 µs ±102% | 53.6 µs ±91% | 51.6 µs ±51% | 48.8 µs ±52% |
| InsertParallelFull/g=8 | **12.2 µs** ±47% | 64.0 µs ±39% | 79.4 µs ±54% | 47.7 µs ±12% |
| InsertParallelFull/g=64 | **1.67 µs** ±10% | 106 µs ±42% | 28.4 ms ±20% | 83.3 µs ±4% |
| Real/insert | 569 µs ±2% | 572 µs ±2% | 1.02 ms ±2% | 722 µs ±3% |
| Real/query | **215 µs** ±2% | 368 µs ±1% | 559 µs ±1% | 341 µs ±3% |
| Many/n=10 | **2.74 µs** ±1% | 4.84 µs ±1% | 5.32 µs ±1% | 4.40 µs ±2% |
| Many/n=100 | **19.3 µs** ±1% | 34.3 µs ±1% | 33.2 µs ±1% | 26.6 µs ±1% |
| Many/n=1000 | **190 µs** ±1% | 336 µs ±0% | 322 µs ±1% | 253 µs ±1% |
| Large/size=50k | 850 µs ±2% | 826 µs ±3% | 905 µs ±3% | 870 µs ±1% |
| Large/size=200k | 3.51 ms ±3% | 3.38 ms ±3% | 3.74 ms ±8% | 3.58 ms ±2% |
| Readers/g=2 | **7.45 ms** ±1% | 15.6 ms ±3% | 16.0 ms ±4% | 10.9 ms ±1% |
| Readers/g=4 | **4.78 ms** ±2% | 9.46 ms ±4% | 9.81 ms ±7% | 6.85 ms ±2% |
| Readers/g=8 | **4.44 ms** ±4% | 8.43 ms ±4% | 8.34 ms ±8% | 5.99 ms ±3% |
| ReadWrite | **1.62 µs** ±7% | 2.25 µs ±3% | 2.36 µs ±2% | 4.94 µs ±7% |
| geomean | 67.4 µs | 130 µs | 263 µs | 152 µs |

Rates, higher is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Large/size=50k | 5885 MB/s ±2% | 6051 MB/s ±3% | 5527 MB/s ±3% | 5744 MB/s ±1% |
| Large/size=200k | 5695 MB/s ±2% | 5923 MB/s ±3% | 5353 MB/s ±8% | 5585 MB/s ±2% |
| ReadWrite | **47847 writes/s** ±5% | 16267 writes/s ±1% | 28671 writes/s ±7% | 20189 writes/s ±3% |

Allocations per op, lower is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert | 6 | 6 | 7 | **5** |
| InsertTx | 6.50k | 6.51k | 7.50k | **4.76k** |
| Point | **15** | 19 | 31 | 18 |
| Scan | **400k** | 800k | 800k | **400k** |
| Aggregate | **1.01k** | 2.00k | 2.01k | **1.01k** |
| PointParallel | **14** | 18 | 30 | 19 |
| InsertParallel/g=1 | **5** | **5** | 6 | **5** |
| InsertParallel/g=8 | 11 | **6** | 7 | **6** |
| InsertParallel/g=64 | 11 | **6** | 47 | 8 |
| InsertParallelFull/g=1 | **5** | **5** | 6 | **5** |
| InsertParallelFull/g=8 | 10 | **6** | 7 | **6** |
| InsertParallelFull/g=64 | 11 | **6** | 77 | 8 |
| Real/insert | 4.65k | 4.65k | 5.05k | **2.96k** |
| Real/query | **4.44k** | 7.91k | 7.93k | **4.44k** |
| Many/n=10 | **58** | 78 | 90 | 67 |
| Many/n=100 | **508** | 708 | 720 | 517 |
| Many/n=1000 | **5.75k** | 8.50k | 8.51k | 5.76k |
| Large/size=50k | **408** | 608 | 620 | 417 |
| Large/size=200k | **408** | 609 | 620 | 417 |
| Readers/g=2 | **400k** | 800k | 800k | **400k** |
| Readers/g=4 | **400k** | 800k | 800k | **400k** |
| Readers/g=8 | **400k** | 800k | 800k | **400k** |
| ReadWrite | **15** | 19 | 31 | 19 |

<!-- /bench:darwin-arm64 -->

## Many writers at once

`TestContention` in `bench/contention_test.go` has 64 or 256 goroutines write at once, 30 s for each case on each driver, with `busy_timeout` 5 s for every driver, and counts the writes that got `database is locked`. A transfer is a transaction that reads two rows and updates them. Work inside a transaction is time the program spends there holding the write lock, as a program that computes something between its statements does. Each case checks that the balances still add up. `benchrun contention` runs it on every driver (see [bench/README.md](../bench/README.md)).

<!-- bench:contention-linux-amd64 -->
Commit `0d24c63`, Go 1.27.4, cgo with gcc (Ubuntu 15.2.0-16ubuntu1) 15.2.0, AMD EPYC 7B13, Linux 7.0.0-1017-gcp x86_64, GOMAXPROCS 4 of 4 threads, 2026-11-29. Load average (1, 5, 15 minutes) before: 2.55 2.14 1.44, after: 3.00 2.40 1.95.

**The slowest write** (a transaction, or an autocommit statement), and how many writes got `database is locked`, in 30 s of each:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 13.4 ms | 3.83 s | 2.83 s | 77.6 ms |
| Transactions, 64 goroutines, deferred | 1.89 s, 5955730 locked | 979 ms, 3623021 locked | 56.2 ms, 1932841 locked | 1.65 s, 2464977 locked |
| Transactions, 64 goroutines, `_txlock=immediate` | 27.4 ms | 4.93 s | 4.43 s | 197 ms |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 164 ms | 5.01 s, 35 locked | 5.01 s, 19 locked | 1.52 s |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 163 ms | 4.94 s, 56 locked | 5.01 s, 28 locked | 1.66 s |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 101 ms | 5.01 s, 266 locked | 5.01 s, 252 locked | 3.72 s |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 330 ms | 5.01 s, 273 locked | 5.02 s, 244 locked | 4.85 s |

**Writes done per second**, all goroutines together:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 297k writes/s | 47458 writes/s | 32624 writes/s | 30197 writes/s |
| Transactions, 64 goroutines, deferred | 5298 writes/s | 2424 writes/s | 1656 writes/s | 1531 writes/s |
| Transactions, 64 goroutines, `_txlock=immediate` | 15448 writes/s | 13759 writes/s | 9322 writes/s | 8650 writes/s |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 430 writes/s | 370 writes/s | 359 writes/s | 358 writes/s |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 427 writes/s | 378 writes/s | 362 writes/s | 351 writes/s |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 1681 writes/s | 774 writes/s | 742 writes/s | 1722 writes/s |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 837 writes/s | 699 writes/s | 720 writes/s | 622 writes/s |

**The largest WAL** while the case ran. A WAL that keeps growing means the checkpoints copied less than was written, and the writes have not paid for the rest yet:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 3.95 MiB | 5.51 GiB | 3.79 GiB | 3.51 GiB |
| Transactions, 64 goroutines, deferred | 112 MiB | 460 MiB | 314 MiB | 281 MiB |
| Transactions, 64 goroutines, `_txlock=immediate` | 3.93 MiB | 2.55 GiB | 1.74 GiB | 1.61 GiB |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 3.93 MiB | 47.4 MiB | 69.1 MiB | 69.1 MiB |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 3.94 MiB | 61.3 MiB | 104 MiB | 109 MiB |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 3.93 MiB | 4.37 MiB | 4.71 MiB | 3.99 MiB |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 3.93 MiB | 131 MiB | 139 MiB | 120 MiB |

<!-- /bench:contention-linux-amd64 -->

- **Deferred transactions that read before they write** fail most of the time with every driver. In WAL mode such a transaction cannot wait for the write lock: once another writer commits, the snapshot it read is old. Start them with `_txlock=immediate`.
- **With `_txlock=immediate`, or a first statement that writes,** no write of this driver got `database is locked`, and the slowest took 27 to 330 ms. Writers of one process wait for each other in a queue, in the order they came, so a write waits for the writes ahead of it and no more. With the other drivers they race for SQLite's lock and sleep longer and longer between tries: most writes get through fast, and a few lose again and again until the busy timeout. mattn and modernc had writes fail that way in all but one such case, while most writes waited a few milliseconds. ncruces had none in this run.
- **The waits are spread evenly**, so the median is longer with this driver where writers queue: with 2 ms of work in each transaction, 148 ms against 6 to 7 ms with mattn and modernc, and the 99th percentile 163 ms against 2.7 s.
- **Writes per second** are 12 to 20% higher than mattn's in transactions, 2.2 times with `synchronous=FULL`, and 6.3 times for autocommit inserts, which group commit merges.
- **The WAL of the other drivers grew to gigabytes** in 30 s on this machine: 5.51 GiB for mattn with autocommit inserts and 2.55 GiB with `_txlock=immediate`, 1.61 to 3.79 GiB for modernc and ncruces. SQLite starts the WAL over only at a moment when no connection reads it, and their 64 writers are all inside SQLite, in a transaction or retrying in the busy handler, so that moment does not come. Nothing is lost, but the file keeps its disk space after the load stops. After 30 s of such inserts and a crash, the first read of mattn's database took 2.2 s with the WAL in the page cache and 33 s without, modernc's 1.7 s and 19 s, against 2.3 ms and 63 ms for this driver (`TestReopenAfterCrash`, see [bench/README.md](../bench/README.md)). This driver queues its writers before they enter SQLite and starts the WAL over each 1000 frames: it stayed under 4 MiB, and reached 112 MiB with deferred transactions, whose 64 overlapping reads keep every reader slot of SQLite taken and so can hold off the start over at the 64 MiB limit (see [architecture.md](architecture.md#a-limit-on-the-length-of-the-wal)). On an Apple M4 with 10 cores mattn's WAL stayed at 12 MiB, so how far it grows depends on the machine.

### On Windows

The same test on GitHub's Windows runners, `windows-2025` (x64) and `windows-11-arm` (Arm), every driver on one runner per architecture, run by the `bench-windows` workflow (see [bench/README.md](../bench/README.md)). mattn's cgo is built with the runner's MinGW gcc on x64 and with llvm-mingw on Arm, because the gcc of the Arm runner builds only x86-64. On x64 the databases are on the runner's work disk: on its system disk a flush waited seconds at some minutes of a job, which fell on whichever driver ran then. These runners are shared virtual machines, so their times move more from run to run than those of the linux machine above. The counts of `database is locked` are the part to read.

<!-- bench:contention-windows-amd64 -->
Commit `781bd18`, Go 1.27.4, cgo with gcc (x86_64-posix-seh-rev1, Built by MinGW-Builds project) 15.2.0, AMD EPYC 9V74 80-Core Processor, Windows 10.0.26100.33828 amd64, GOMAXPROCS 4 of 4 threads, 2026-11-29.

**The slowest write** (a transaction, or an autocommit statement), and how many writes got `database is locked`, in 30 s of each:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 16.1 ms | 5.34 s, 24 locked | 5.06 s, 16 locked | 181 ms |
| Transactions, 64 goroutines, deferred | 890 ms, 4545741 locked | 1.72 s, 2550485 locked | 64.6 ms, 1237274 locked | 1.39 s, 2539199 locked |
| Transactions, 64 goroutines, `_txlock=immediate` | 30.8 ms | 5.49 s, 138 locked | 5.02 s, 97 locked | 1.86 s |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 176 ms | 5.51 s, 303 locked | 5.02 s, 329 locked | 4.87 s, 22 locked |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 175 ms | 5.58 s, 262 locked | 5.02 s, 300 locked | 4.86 s, 8 locked |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 126 ms | 5.50 s, 219 locked | 5.02 s, 192 locked | 1.27 s |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 412 ms | 5.57 s, 1277 locked | 5.02 s, 1229 locked | 4.95 s, 10 locked |

**Writes done per second**, all goroutines together:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 269k writes/s | 52883 writes/s | 46469 writes/s | 33991 writes/s |
| Transactions, 64 goroutines, deferred | 1166 writes/s | 5304 writes/s | 3476 writes/s | 1309 writes/s |
| Transactions, 64 goroutines, `_txlock=immediate` | 11827 writes/s | 17838 writes/s | 15404 writes/s | 14230 writes/s |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 403 writes/s | 401 writes/s | 416 writes/s | 411 writes/s |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 400 writes/s | 398 writes/s | 420 writes/s | 409 writes/s |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 3978 writes/s | 4129 writes/s | 4033 writes/s | 3747 writes/s |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 659 writes/s | 650 writes/s | 747 writes/s | 754 writes/s |

**The largest WAL** while the case ran. A WAL that keeps growing means the checkpoints copied less than was written, and the writes have not paid for the rest yet:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 3.96 MiB | 16.3 MiB | 12.7 MiB | 13.3 MiB |
| Transactions, 64 goroutines, deferred | 224 MiB | 736 MiB | 655 MiB | 194 MiB |
| Transactions, 64 goroutines, `_txlock=immediate` | 3.93 MiB | 6.44 MiB | 6.30 MiB | 5.64 MiB |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 3.93 MiB | 3.96 MiB | 3.96 MiB | 3.96 MiB |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 3.94 MiB | 3.99 MiB | 4.00 MiB | 4.03 MiB |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 3.93 MiB | 3.95 MiB | 3.95 MiB | 3.96 MiB |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 3.93 MiB | 3.96 MiB | 4.00 MiB | 5.06 MiB |

<!-- /bench:contention-windows-amd64 -->

<!-- bench:contention-windows-arm64 -->
Commit `781bd18`, Go 1.27.4, cgo with clang version 23.1.5 (https://github.com/llvm/llvm-project.git 392dfff97d29b59d77e5cac6d4b6ef2585fe7117), Cobalt 100, Windows 10.0.26200.9974 arm64, GOMAXPROCS 4 of 4 threads, 2026-11-29.

**The slowest write** (a transaction, or an autocommit statement), and how many writes got `database is locked`, in 30 s of each:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 546 ms | 5.52 s, 10 locked | 5.05 s, 58 locked | 478 ms |
| Transactions, 64 goroutines, deferred | 2.72 s, 2996234 locked | 1.58 s, 2153363 locked | 55.2 ms, 326381 locked | 1.60 s, 2827965 locked |
| Transactions, 64 goroutines, `_txlock=immediate` | 179 ms | 5.53 s, 139 locked | 5.07 s, 69 locked | 905 ms |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 538 ms | 5.60 s, 221 locked | 5.04 s, 62 locked | 2.64 s |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 314 ms | 5.99 s, 241 locked | 5.04 s, 53 locked | 2.69 s |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 420 ms | 5.52 s, 298 locked | 5.04 s, 164 locked | 4.01 s |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 673 ms | 5.63 s, 1126 locked | 6.03 s, 732 locked | 5.00 s, 18 locked |

**Writes done per second**, all goroutines together:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 156k writes/s | 22837 writes/s | 10446 writes/s | 8893 writes/s |
| Transactions, 64 goroutines, deferred | 999 writes/s | 3904 writes/s | 687 writes/s | 915 writes/s |
| Transactions, 64 goroutines, `_txlock=immediate` | 4649 writes/s | 6922 writes/s | 2469 writes/s | 2038 writes/s |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 378 writes/s | 379 writes/s | 370 writes/s | 367 writes/s |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 365 writes/s | 363 writes/s | 362 writes/s | 365 writes/s |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 225 writes/s | 245 writes/s | 189 writes/s | 157 writes/s |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 546 writes/s | 599 writes/s | 440 writes/s | 404 writes/s |

**The largest WAL** while the case ran. A WAL that keeps growing means the checkpoints copied less than was written, and the writes have not paid for the rest yet:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 3.95 MiB | 286 MiB | 1.21 GiB | 1.03 GiB |
| Transactions, 64 goroutines, deferred | 192 MiB | 707 MiB | 123 MiB | 166 MiB |
| Transactions, 64 goroutines, `_txlock=immediate` | 3.93 MiB | 9.36 MiB | 479 MiB | 396 MiB |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 3.93 MiB | 4.55 MiB | 67.5 MiB | 71.0 MiB |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 3.94 MiB | 4.66 MiB | 112 MiB | 114 MiB |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 3.93 MiB | 3.94 MiB | 8.31 MiB | 29.8 MiB |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 3.93 MiB | 4.00 MiB | 84.6 MiB | 78.0 MiB |

<!-- /bench:contention-windows-arm64 -->

- **With `_txlock=immediate`, or a first statement that writes,** no write of this driver got `database is locked` on x64 or on Arm, and the slowest took 30.8 to 673 ms. mattn and modernc had writes fail that way in every such case, ncruces with 256 goroutines (10 on x64, 18 on Arm) and with 2 ms of work in each transaction on x64 (22 and 8).
- **Short transactions are slower than mattn's on Windows.** With `_txlock=immediate` and nothing done inside, this driver does 11827 a second on x64 and 4649 on Arm, mattn 17838 and 6922, where on linux this driver does more than mattn (15448 against 13759). This driver's writers take the lock in turn, so almost every transaction runs on a connection that did not make the last commit, and SQLite drops that connection's page cache and reads the pages again, which costs more on Windows than on linux. With mattn the connection that just committed goes again while the others sleep in SQLite's busy handler, so its cache stays warm, and 138 of its writes on x64 and 139 on Arm got `database is locked`. With 1 or 2 ms of work in each transaction the drivers are even: 400 to 659 writes a second for this driver against 398 to 650 for mattn on x64, and 365 to 546 against 363 to 599 on Arm.
- **Autocommit inserts**, which group commit merges, are still the most: 269k a second on x64 and 156k on Arm, against 52883 and 22837 for mattn.
- **The WAL of the other drivers** reached 286 MiB to 1.21 GiB in the insert case on Arm, and 13 to 16 MiB on x64, where the disk is fast, against 4 MiB for this driver. With deferred transactions this driver's reached 224 MiB on x64 and 192 MiB on Arm, less than mattn's (736 and 707 MiB) and more than ncruces's (194 and 166 MiB) and, on Arm, modernc's (123 MiB) (see [wal-growth.md](wal-growth.md)).

## Replication

[Replication](replication.md) copies each commit inside the program, so it costs CPU in the program's process. `BenchmarkGroupCommit` in `replica` inserts one row per call from 8 or 64 goroutines at once (WAL, `synchronous=NORMAL`), with replication off and on. The store is a MinIO on another core of the same machine, so that its work does not fall on the benchmark's, as a store on another machine's would not.

Commit `8671819`, Go 1.27.4, AMD EPYC 7B13 (4 cores, no SMT), Linux 7.0.0-1017-gcp, 2026-11-20. 6 runs each, compared with benchstat (`~` is no difference it can tell from noise). Load average 0.00 before and 2.42 after. The raw output is in [bench/published/replica/](../bench/published/replica/).

One core (`GOMAXPROCS=1` on core 0, MinIO on core 3):

```
              replica off    replica on
g=8           24.27µ ± 3%    24.13µ ± 3%        ~ (p=0.818 n=6)
g=64          22.28µ ± 2%    23.08µ ± 1%   +3.57% (p=0.002 n=6)
geomean       23.25µ         23.60µ        +1.48%
```

Three cores (`GOMAXPROCS=3` on cores 0 to 2, MinIO on core 3):

```
              replica off    replica on
g=8           12.20µ ±  2%   12.33µ ±  2%        ~ (p=0.180 n=6)
g=64           4.154µ ± 4%    4.098µ ± 10%       ~ (p=0.937 n=6)
geomean        7.118µ         7.107µ        -0.15%
```

So an insert costs at most about 4% more with replication on, and on three cores no difference shows. Run it with a MinIO binary, pinned away from the benchmark (on linux, `MINIO` can name a script that runs `taskset -c 3 minio "$@"`, and the test runs under `taskset -c 0`):

```sh
MINIO=<minio> go test ./replica -run '^$' -bench GroupCommit -benchtime 3s -count 6
```

## Against SQLite in C

The same SQLite 3.54.1 with the options of `engine/sqlite.c`, built by clang `-O2` into a C program that calls the C API itself. The workloads and the four columns are in [bench/README.md](../bench/README.md#against-sqlite-in-c). In short: SQLite(C) and liustack/sqlite(direct) prepare each statement once and run it again and again, calling the C API or the driver itself. The two columns (database/sql) read and write as a program would: a `*sql.Conn` for each reader with `QueryRowContext`, and `db.Exec` for each write. mattn runs SQLite's C through cgo.

### linux/amd64

<!-- bench:native-linux-amd64 -->
Commit `0d24c63`, Go 1.27.4, Ubuntu clang version 22.1.8 (++20260714015917+ca7933e47d3a-1~exp1~20260714135927.17), AMD EPYC 7B13, Linux 7.0.0-1017-gcp x86_64, GOMAXPROCS 4 of 4 threads, 2026-11-29. The median of 10 runs, ± is its 95% confidence interval. Load average (1, 5, 15 minutes) before: 0.12 1.09 1.27, after: 5.82 4.20 3.62.

**How fast the engine computes.** The time each job takes on one connection to `:memory:`, lower is better. The last column is how much longer liustack/sqlite takes than C:

| Benchmark | SQLite(C) | liustack/sqlite | slower than C |
| :-- | --: | --: | --: |
| Insert 1M rows in one statement | **472 ms** ±4% | 520 ms ±1% | +10% |
| Index 1M texts | **394 ms** ±0% | 398 ms ±1% | +1% |
| Sort 1M texts | **3.98 s** ±2% | 4.51 s ±1% | +13% |
| Average 1M rows in 1000 groups | **312 ms** ±1% | 378 ms ±3% | +21% |
| Join 300k rows to a table of 1M on its key | **76.2 ms** ±2% | 88.4 ms ±2% | +16% |
| Recursive CTE of 2M steps | **442 ms** ±1% | 483 ms ±0% | +9% |
| LIKE and string functions on 1M texts | **85.2 ms** ±3% | 90.3 ms ±0% | +6% |
| Build and read 300k JSON objects | **413 ms** ±1% | 489 ms ±1% | +19% |
| sqrt, sin, log and pow of 1M numbers | **162 ms** ±3% | 196 ms ±1% | +21% |
| 4 FTS5 searches in 200k documents | **2.94 ms** ±1% | 3.41 ms ±0% | +16% |
| geomean | 205 ms | 232 ms | +13% |

**Throughput.** Reads or writes done per second by all threads together, on a file of 100k rows in WAL mode, higher is better:

| Benchmark | SQLite(C) | liustack/sqlite(direct) | liustack/sqlite(database/sql) | mattn(database/sql) |
| :-- | --: | --: | --: | --: |
| 1 thread, each reads one row by key | 194k reads/s ±1% | **376k reads/s** ±2% | 292k reads/s ±3% | 103k reads/s ±2% |
| 8 threads, each reads one row by key | 1198k reads/s ±11% | **1351k reads/s** ±3% | 1039k reads/s ±4% | 450k reads/s ±4% |
| 64 threads, each reads one row by key | 1158k reads/s ±5% | **1357k reads/s** ±4% | 990k reads/s ±5% | 462k reads/s ±5% |
| 1 thread, each reads one row by key, whole file in cache | 244k reads/s ±1% | **733k reads/s** ±4% | 488k reads/s ±3% | 116k reads/s ±1% |
| 8 threads, each reads one row by key, whole file in cache | 1662k reads/s ±13% | **2404k reads/s** ±4% | 1602k reads/s ±4% | 499k reads/s ±5% |
| 64 threads, each reads one row by key, whole file in cache | 1375k reads/s ±9% | **2225k reads/s** ±6% | 1405k reads/s ±5% | 364k reads/s ±5% |
| 8 threads read as above while 8 others write | 1191k reads/s ±5% | 1104k reads/s ±6% | 689k reads/s ±4% | 171k reads/s ±3% |
| 8 threads, each inserts one row, while 8 others read | 2006 writes/s ±33% | 17122 writes/s ±20% | **25689 writes/s** ±15% | 15926 writes/s ±3% |
| 64 threads, each inserts one row, `synchronous=FULL` | 857 writes/s ±3% | 58543 writes/s ±4% | 57966 writes/s ±4% | 868 writes/s ±2% |

<!-- /bench:native-linux-amd64 -->

### darwin/arm64

<!-- bench:native-darwin-arm64 -->
Commit `0d24c63`, Go 1.27.2, Homebrew clang version 22.1.8, Apple M4, Darwin 24.3.0 arm64, GOMAXPROCS 10 of 10 threads, 2026-11-29. The median of 10 runs, ± is its 95% confidence interval. Load average (1, 5, 15 minutes) before: 2.58 3.21 3.24, after: 7.94 8.38 7.25.

**How fast the engine computes.** The time each job takes on one connection to `:memory:`, lower is better. The last column is how much longer liustack/sqlite takes than C:

| Benchmark | SQLite(C) | liustack/sqlite | slower than C |
| :-- | --: | --: | --: |
| Insert 1M rows in one statement | **191 ms** ±2% | 241 ms ±3% | +26% |
| Index 1M texts | 210 ms ±2% | 214 ms ±3% | +2% |
| Sort 1M texts | **1.57 s** ±3% | 1.75 s ±3% | +12% |
| Average 1M rows in 1000 groups | **153 ms** ±4% | 199 ms ±7% | +30% |
| Join 300k rows to a table of 1M on its key | **36.1 ms** ±1% | 46.3 ms ±1% | +28% |
| Recursive CTE of 2M steps | **200 ms** ±1% | 244 ms ±1% | +22% |
| LIKE and string functions on 1M texts | **46.5 ms** ±1% | 47.8 ms ±7% | +3% |
| Build and read 300k JSON objects | **211 ms** ±1% | 231 ms ±1% | +9% |
| sqrt, sin, log and pow of 1M numbers | **67.5 ms** ±1% | 89.8 ms ±1% | +33% |
| 4 FTS5 searches in 200k documents | **1.26 ms** ±2% | 1.81 ms ±1% | +43% |
| geomean | 94.7 ms | 114 ms | +20% |

**Throughput.** Reads or writes done per second by all threads together, on a file of 100k rows in WAL mode, higher is better:

| Benchmark | SQLite(C) | liustack/sqlite(direct) | liustack/sqlite(database/sql) | mattn(database/sql) |
| :-- | --: | --: | --: | --: |
| 1 thread, each reads one row by key | 671k reads/s ±4% | **1062k reads/s** ±4% | 818k reads/s ±3% | 326k reads/s ±3% |
| 8 threads, each reads one row by key | 919k reads/s ±2% | **1689k reads/s** ±3% | 1492k reads/s ±2% | 779k reads/s ±4% |
| 64 threads, each reads one row by key | 811k reads/s ±5% | **1601k reads/s** ±3% | 1349k reads/s ±2% | 684k reads/s ±3% |
| 1 thread, each reads one row by key, whole file in cache | 882k reads/s ±4% | **2032k reads/s** ±1% | 1442k reads/s ±2% | 396k reads/s ±2% |
| 8 threads, each reads one row by key, whole file in cache | 1405k reads/s ±2% | **3889k reads/s** ±1% | 3125k reads/s ±1% | 873k reads/s ±3% |
| 64 threads, each reads one row by key, whole file in cache | 1201k reads/s ±7% | **3182k reads/s** ±7% | 2579k reads/s ±5% | 759k reads/s ±2% |
| 8 threads read as above while 8 others write | 585k reads/s ±10% | 601k reads/s ±3% | 565k reads/s ±3% | 317k reads/s ±4% |
| 8 threads, each inserts one row, while 8 others read | 17922 writes/s ±3% | **80057 writes/s** ±2% | 70411 writes/s ±3% | 18031 writes/s ±2% |
| 64 threads, each inserts one row, `synchronous=FULL` | 21710 writes/s ±45% | 560k writes/s ±3% | 535k writes/s ±3% | 42659 writes/s ±10% |

<!-- /bench:native-darwin-arm64 -->

What the tables show:

- **Work inside the engine** takes up to 21% longer than in C on linux and up to 43% on darwin, 13% and 20% in the geometric mean, and within 6% of C for an index build or `LIKE`: the Go assembly the C becomes is close to, but not as good as, what clang makes for the machine. The engine also uses musl's string and math functions, the math ones built without fused multiply-add so that every target gives the same bits, where the C program uses the system's.
- **One reader** is faster than in C: liustack/sqlite(direct) reads 1.6 to 3.0 times as many rows a second. In C each read takes the WAL read lock with `fcntl` and gives it back with another, unless another connection of the process holds it. liustack/sqlite keeps the lock about a millisecond after the last reader leaves, so the next read makes no system call (see `internal/vfs`). A system call costs most on the linux VM.
- **Many readers** on linux read more rows than in C: liustack/sqlite(direct) reads 1.1 to 1.6 times as many. C's readers share the lock without system calls too, so part of the lead of one reader is gone. On darwin it stays further ahead, at 1.8 to 2.8 times: there C's readers spend about half their time waiting on the pthread mutex that guards the WAL locks of the process, which macOS puts to sleep in the kernel when threads contend for it. liustack/sqlite's readers join a lock the process holds with one atomic step, and wait for no mutex.
- **Through `database/sql`** a read takes 13 to 58% more time than liustack/sqlite(direct): that is the work of `database/sql` itself, and with 8 readers or more on linux it leaves liustack/sqlite at 85 to 102% of C. mattn pays the same and a cgo call on top. The connection keeps the statement of a read query, so the query is not prepared again each time (see [docs/architecture.md](architecture.md#statements-kept-for-queries)). A `*sql.Stmt` would take the lock of the `*sql.DB` on every query, even one prepared on a `*sql.Conn`, which is why the benchmark uses none.
- **Readers next to writers** read about as many rows as C's when they call liustack/sqlite directly (93% on linux, where the two intervals overlap, and 103% on darwin), and through `database/sql` 58% on linux and 97% on darwin. The writers beside them insert 8.5 to 13 times as many rows as C's on linux and 3.9 to 4.5 times on darwin. The more the writers commit, the less the readers read, with any driver: a reader that sees a new commit drops the pages it holds and reads them again (see [busy-cores.md](busy-cores.md#6-how-to-measure-it)). mattn, through `database/sql` too, inserts about three fifths as many rows on linux and reads about a quarter as many.
- **Writes** are where group commit shows: one commit carries many inserts, so with 64 writers and `synchronous=FULL`, where each of C's writers waits for its own fsync, liustack/sqlite inserts 25 to 68 times as many rows. Next to readers it inserts 3.9 to 13 times as many as C.

## What the numbers say

- **Reads** are faster than with cgo: one row by key in about half the time (3.83 µs against 7.23 to 9.39 µs on linux), 100k rows in 36 ms against 55 to 83 ms, a user with its 400 comments in 518 µs against 826 µs to 1.13 ms. A call into the engine is a plain Go call, with no cgo crossing, and a read transaction takes no lock in the kernel when another read of the process is running or just ended (see `internal/vfs`).
- **Many writers** are where group commit shows: from 8 writers up, one commit carries many inserts. At 64 writers an insert costs 3.36 µs against 23 to 31 µs with the other drivers (4 threads). With `synchronous=FULL` the gap grows with the cost of a commit: at 64 writers an insert costs 28.5 µs against 1.38 to 24.9 ms. On the Mac, modernc at 64 writers spends its time in SQLite's busy handler, whose sleeps grow the longer a writer waits.
- **Readers next to a writer** (ReadWrite, 4 threads): this driver serves the readers fastest (2.60 µs a read against 4.03 to 7.10 µs) and its writer writes the most (41.0k writes a second, against 26.6k with ncruces and 15.3k with mattn).
- **One writer** (Insert) is close to mattn on both machines. The time goes to the WAL write and the locks SQLite's protocol asks for, the same system calls for every driver.
- **Join and group** (Aggregate), which is all work inside the engine, takes as long as with cgo on linux and 11% longer on darwin: the engine is the same C, compiled by LLVM, and the Go assembly it becomes is close to, but not as good as, what clang makes for the machine.
- **Large text values** are read 10% slower than with mattn on linux (100 rows of 200 KB in 8.97 ms against 8.13 ms) and faster than with modernc and ncruces. On darwin the four are even.
- **Allocations**: a number is copied straight into the `Scan` destination (`driver.RowsColumnScanner`, Go 1.27), without boxing it in an interface, so a scan allocates half as often as with mattn and modernc.
- **Against SQLite in C**, work inside the engine takes 13% (linux) and 20% (darwin) longer in the geometric mean. One reader is faster than C, as a read makes no system call for its lock. Many readers on linux read more rows than C's calling liustack/sqlite directly, and 85 to 102% through `database/sql`. With group commit, 64 writers insert 25 to 68 times as many rows. Readers next to writers on linux read 93% of C's rows calling liustack/sqlite directly and 58% through `database/sql`, with writers that insert 8.5 to 13 times as many.
- **Point on linux** includes one `fstat` per query, for every driver: when the WAL is empty, as it is in a fresh copy of the fixture, SQLite reads the size of the database file at the start of each read. A system call costs about 0.8 µs on this VM, which is most of the gap between linux and darwin in that row.

## Running them again

`make bench` on a quiet machine, `benchrun publish` to make a set of `bench/published/`, then `make bench-docs` to write the tables. The steps and the options are in [bench/README.md](../bench/README.md). On a shared machine, pin the single-thread runs to one core (`taskset`, `GOMAXPROCS=1`) and take the parallel runs only when nothing else runs.
