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
Commit `9f17bb9`, Go 1.27.4, AMD EPYC 7B13, Linux 7.0.0-1017-gcp x86_64, GOMAXPROCS 1 of 1 threads, 2026-12-02. The median of 6 runs, ± is its 95% confidence interval. Load average (1, 5, 15 minutes) before: 0.56 0.36 0.45, after: 1.13 1.12 0.93.

Time per op, lower is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert | **21.7 µs** ±1% | 23.2 µs ±3% | 26.6 µs ±2% | 24.3 µs ±3% |
| InsertTx | **1.43 ms** ±1% | 1.61 ms ±1% | 2.17 ms ±1% | 1.85 ms ±1% |
| Point | **3.82 µs** ±1% | 7.46 µs ±1% | 9.42 µs ±2% | 7.15 µs ±1% |
| Scan | **35.4 ms** ±1% | 82.6 ms ±2% | 78.1 ms ±2% | 54.9 ms ±0% |
| Aggregate | **2.87 ms** ±1% | **2.87 ms** ±1% | 5.00 ms ±4% | 4.78 ms ±2% |
| PointParallel | **3.81 µs** ±1% | 7.35 µs ±1% | 9.30 µs ±2% | 7.13 µs ±1% |
| InsertParallel/g=1 | **21.6 µs** ±2% | 23.3 µs ±1% | 26.5 µs ±1% | 24.7 µs ±2% |
| InsertParallel/g=8 | 21.9 µs ±1% | 21.4 µs ±11% | 25.5 µs ±7% | 24.7 µs ±2% |
| InsertParallel/g=64 | **20.3 µs** ±2% | 21.4 µs ±3% | 29.9 µs ±7% | 30.3 µs ±3% |
| InsertParallelFull/g=1 | 1.35 ms ±8% | 1.32 ms ±3% | 1.35 ms ±13% | 1.35 ms ±4% |
| InsertParallelFull/g=8 | **346 µs** ±3% | 3.30 ms ±16% | 3.39 ms ±16% | 1.33 ms ±6% |
| InsertParallelFull/g=64 | **29.7 µs** ±8% | 4.55 ms ±24% | 6.37 ms ±43% | 1.46 ms ±6% |
| Real/insert | **1.55 ms** ±1% | 1.77 ms ±1% | 2.22 ms ±2% | 2.09 ms ±1% |
| Real/query | **480 µs** ±4% | 902 µs ±2% | 1.13 ms ±1% | 826 µs ±1% |
| Many/n=10 | **8.94 µs** ±2% | 17.0 µs ±3% | 17.9 µs ±1% | 14.2 µs ±1% |
| Many/n=100 | **59.2 µs** ±2% | 109 µs ±5% | 103 µs ±1% | 80.8 µs ±0% |
| Many/n=1000 | **586 µs** ±0% | 1.05 ms ±3% | 968 µs ±1% | 765 µs ±1% |
| Large/size=50k | 2.28 ms ±2% | **2.09 ms** ±3% | 2.44 ms ±2% | 2.35 ms ±3% |
| Large/size=200k | 9.05 ms ±2% | **8.21 ms** ±2% | 9.42 ms ±2% | 9.27 ms ±2% |
| Readers/g=2 | **35.5 ms** ±1% | 85.0 ms ±4% | 78.6 ms ±1% | 55.4 ms ±0% |
| Readers/g=4 | **35.6 ms** ±1% | 85.5 ms ±2% | 78.9 ms ±2% | 55.5 ms ±1% |
| Readers/g=8 | **35.9 ms** ±2% | 86.3 ms ±4% | 80.2 ms ±1% | 56.1 ms ±1% |
| ReadWrite | **2.67 µs** ±3% | 4.48 µs ±8% | 6.58 µs ±4% | 8.21 µs ±2% |
| geomean | 318 µs | 618 µs | 711 µs | 556 µs |

Rates, higher is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Large/size=50k | 2193 MB/s ±2% | **2396 MB/s** ±2% | 2050 MB/s ±2% | 2132 MB/s ±3% |
| Large/size=200k | 2210 MB/s ±2% | **2436 MB/s** ±2% | 2124 MB/s ±2% | 2157 MB/s ±2% |
| ReadWrite | 5487 writes/s ±27% | 4128 writes/s ±26% | 6987 writes/s ±24% | 4899 writes/s ±17% |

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
| InsertParallelFull/g=64 | **11** | 19 | 31 | 108 |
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

<!-- /bench:linux-amd64-1thread -->

### All 4 cores

Nothing else running on the machine. Only the workloads that use several goroutines.

<!-- bench:linux-amd64-4threads -->
Commit `9f17bb9`, Go 1.27.4, AMD EPYC 7B13, Linux 7.0.0-1017-gcp x86_64, GOMAXPROCS 4 of 4 threads, 2026-12-02. The median of 6 runs, ± is its 95% confidence interval. Load average (1, 5, 15 minutes) before: 0.95 1.09 0.92, after: 2.32 2.00 1.44.

Time per op, lower is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| PointParallel | 1.77 µs ±45% | 2.82 µs ±20% | 3.91 µs ±4% | 2.61 µs ±21% |
| InsertParallel/g=1 | 22.0 µs ±0% | 21.7 µs ±2% | 25.3 µs ±2% | 23.3 µs ±1% |
| InsertParallel/g=8 | **10.6 µs** ±3% | 20.7 µs ±10% | 26.0 µs ±10% | 23.6 µs ±1% |
| InsertParallel/g=64 | **3.54 µs** ±2% | 21.8 µs ±6% | 29.8 µs ±7% | 29.5 µs ±11% |
| InsertParallelFull/g=1 | 1.30 ms ±6% | 1.29 ms ±6% | 1.31 ms ±3% | 1.31 ms ±7% |
| InsertParallelFull/g=8 | **323 µs** ±7% | 2.06 ms ±13% | 1.85 ms ±32% | 1.32 ms ±4% |
| InsertParallelFull/g=64 | **29.7 µs** ±7% | 23.4 ms ±26% | 20.5 ms ±64% | 1.36 ms ±5% |
| Readers/g=2 | **17.0 ms** ±3% | 40.2 ms ±1% | 38.4 ms ±5% | 28.0 ms ±1% |
| Readers/g=4 | **9.73 ms** ±5% | 22.8 ms ±3% | 22.3 ms ±6% | 15.6 ms ±1% |
| Readers/g=8 | **9.53 ms** ±8% | 22.1 ms ±8% | 21.4 ms ±5% | 15.3 ms ±17% |
| ReadWrite | **2.83 µs** ±15% | 4.61 µs ±20% | 7.86 µs ±10% | 5.09 µs ±27% |
| geomean | 121 µs | 452 µs | 505 µs | 318 µs |

Rates, higher is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| ReadWrite | **38888 writes/s** ±7% | 14139 writes/s ±12% | 4438 writes/s ±7% | 27563 writes/s ±8% |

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
Commit `9f17bb9`, Go 1.27.2, Apple M4, Darwin 24.3.0 arm64, GOMAXPROCS 10 of 10 threads, 2026-12-02. The median of 10 runs, ± is its 95% confidence interval. Load average (1, 5, 15 minutes) before: 2.32 2.09 2.66, after: 4.39 3.55 3.35.

Time per op, lower is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert | 6.17 µs ±15% | 6.07 µs ±5% | 7.50 µs ±4% | 6.96 µs ±4% |
| InsertTx | 498 µs ±11% | 559 µs ±13% | 762 µs ±4% | 577 µs ±4% |
| Point | **1.12 µs** ±4% | 1.93 µs ±6% | 2.83 µs ±1% | 2.04 µs ±2% |
| Scan | **14.3 ms** ±12% | 29.9 ms ±12% | 30.3 ms ±1% | 20.6 ms ±3% |
| Aggregate | 1.29 ms ±5% | **1.15 ms** ±7% | 2.68 ms ±4% | 1.88 ms ±3% |
| PointParallel | **1.17 µs** ±7% | 1.55 µs ±9% | 1.75 µs ±5% | 2.35 µs ±2% |
| InsertParallel/g=1 | 6.43 µs ±11% | 6.19 µs ±8% | 7.53 µs ±2% | 7.05 µs ±6% |
| InsertParallel/g=8 | **3.21 µs** ±5% | 6.94 µs ±4% | 8.24 µs ±10% | 44.6 µs ±22% |
| InsertParallel/g=64 | **1.20 µs** ±4% | 8.88 µs ±6% | 1.74 ms ±274% | 84.2 µs ±6% |
| InsertParallelFull/g=1 | 51.1 µs ±18% | 51.3 µs ±31% | 50.4 µs ±33% | 51.0 µs ±52% |
| InsertParallelFull/g=8 | **7.97 µs** ±100% | 71.0 µs ±39% | 67.1 µs ±54% | 51.8 µs ±16% |
| InsertParallelFull/g=64 | **1.67 µs** ±9% | 98.2 µs ±58% | 20.0 ms ±55% | 84.6 µs ±4% |
| Real/insert | 569 µs ±8% | 577 µs ±15% | 1.02 ms ±3% | 740 µs ±3% |
| Real/query | **206 µs** ±1% | 376 µs ±3% | 558 µs ±2% | 345 µs ±2% |
| Many/n=10 | **2.73 µs** ±2% | 4.90 µs ±1% | 5.40 µs ±2% | 4.42 µs ±1% |
| Many/n=100 | **19.3 µs** ±1% | 34.6 µs ±3% | 33.4 µs ±1% | 26.8 µs ±2% |
| Many/n=1000 | **191 µs** ±1% | 336 µs ±2% | 323 µs ±1% | 254 µs ±2% |
| Large/size=50k | 857 µs ±8% | 843 µs ±7% | 913 µs ±3% | 879 µs ±6% |
| Large/size=200k | 3.64 ms ±18% | **3.38 ms** ±3% | 3.76 ms ±2% | 3.58 ms ±13% |
| Readers/g=2 | **7.49 ms** ±15% | 15.9 ms ±10% | 15.9 ms ±4% | 11.0 ms ±8% |
| Readers/g=4 | **5.07 ms** ±3% | 10.3 ms ±21% | 10.3 ms ±7% | 7.31 ms ±6% |
| Readers/g=8 | **4.55 ms** ±5% | 8.82 ms ±6% | 8.69 ms ±5% | 6.33 ms ±7% |
| ReadWrite | **1.65 µs** ±8% | 2.28 µs ±5% | 2.49 µs ±5% | 5.03 µs ±6% |
| geomean | 67.8 µs | 132 µs | 242 µs | 156 µs |

Rates, higher is better:

| Benchmark | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Large/size=50k | 5834 MB/s ±7% | 5933 MB/s ±6% | 5478 MB/s ±3% | 5691 MB/s ±5% |
| Large/size=200k | 5499 MB/s ±15% | **5925 MB/s** ±3% | 5318 MB/s ±2% | 5586 MB/s ±11% |
| ReadWrite | **44094 writes/s** ±4% | 16329 writes/s ±3% | 27941 writes/s ±9% | 19727 writes/s ±5% |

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
| InsertParallel/g=64 | 11 | **6** | 15 | 8 |
| InsertParallelFull/g=1 | **5** | **5** | 6 | **5** |
| InsertParallelFull/g=8 | 10 | **6** | 7 | **6** |
| InsertParallelFull/g=64 | 11 | **6** | 77 | 8 |
| Real/insert | 4.64k | 4.65k | 5.05k | **2.97k** |
| Real/query | **4.41k** | 7.91k | 7.93k | 4.44k |
| Many/n=10 | **58** | 78 | 90 | 67 |
| Many/n=100 | **508** | 708 | 720 | 517 |
| Many/n=1000 | **5.75k** | 8.50k | 8.51k | 5.76k |
| Large/size=50k | **408** | 608 | 620 | 417 |
| Large/size=200k | **408** | 608 | 620 | 417 |
| Readers/g=2 | **400k** | 800k | 800k | **400k** |
| Readers/g=4 | **400k** | 800k | 800k | **400k** |
| Readers/g=8 | **400k** | 800k | 800k | **400k** |
| ReadWrite | **15** | 19 | 31 | 19 |

<!-- /bench:darwin-arm64 -->

## Many writers at once

`TestContention` in `bench/contention_test.go` has 64 or 256 goroutines write at once, 30 s for each case on each driver, with `busy_timeout` 5 s for every driver, and counts the writes that got `database is locked`. A transfer is a transaction that reads two rows and updates them. Work inside a transaction is time the program spends there holding the write lock, as a program that computes something between its statements does. Each case checks that the balances still add up. `benchrun contention` runs it on every driver (see [bench/README.md](../bench/README.md)).

<!-- bench:contention-linux-amd64 -->
Commit `9f17bb9`, Go 1.27.4, cgo with gcc (Ubuntu 15.2.0-16ubuntu1) 15.2.0, AMD EPYC 7B13, Linux 7.0.0-1017-gcp x86_64, GOMAXPROCS 4 of 4 threads, 2026-12-02. Load average (1, 5, 15 minutes) before: 1.66 1.87 1.41, after: 3.06 2.40 1.90.

**The slowest write** (a transaction, or an autocommit statement), and how many writes got `database is locked`, in 30 s of each:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 222 ms | 3.23 s | 4.34 s | 84.9 ms |
| Transactions, 64 goroutines, deferred | 939 ms, 5992224 locked | 1.07 s, 3286606 locked | 71.8 ms, 1600754 locked | 1.42 s, 2448946 locked |
| Transactions, 64 goroutines, `_txlock=immediate` | 17.1 ms | 4.13 s, 1 locked | 3.73 s | 201 ms |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 162 ms | 5.01 s, 24 locked | 5.01 s, 23 locked | 1.90 s |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 161 ms | 5.01 s, 28 locked | 5.01 s, 15 locked | 1.69 s |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 94.8 ms | 5.01 s, 244 locked | 5.01 s, 247 locked | 4.20 s |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 321 ms | 5.01 s, 295 locked | 5.03 s, 234 locked | 4.18 s |

**Writes done per second**, all goroutines together:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 315k writes/s | 47696 writes/s | 32540 writes/s | 29008 writes/s |
| Transactions, 64 goroutines, deferred | 5036 writes/s | 3343 writes/s | 1617 writes/s | 1474 writes/s |
| Transactions, 64 goroutines, `_txlock=immediate` | 18948 writes/s | 13361 writes/s | 9115 writes/s | 8839 writes/s |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 435 writes/s | 364 writes/s | 369 writes/s | 363 writes/s |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 434 writes/s | 365 writes/s | 365 writes/s | 354 writes/s |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 1852 writes/s | 755 writes/s | 735 writes/s | 1742 writes/s |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 863 writes/s | 692 writes/s | 717 writes/s | 586 writes/s |

**The largest WAL** while the case ran. A WAL that keeps growing means the checkpoints copied less than was written, and the writes have not paid for the rest yet:

| Workload | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 3.96 MiB | 5.54 GiB | 3.78 GiB | 3.37 GiB |
| Transactions, 64 goroutines, deferred | 176 MiB | 629 MiB | 308 MiB | 270 MiB |
| Transactions, 64 goroutines, `_txlock=immediate` | 3.93 MiB | 2.48 GiB | 1.70 GiB | 1.65 GiB |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 3.93 MiB | 70.0 MiB | 36.6 MiB | 50.4 MiB |
| Transactions, 64 goroutines, deferred, a write first, 2 ms of work in each | 3.94 MiB | 109 MiB | 72.2 MiB | 110 MiB |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 3.93 MiB | 4.57 MiB | 4.99 MiB | 4.00 MiB |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 3.93 MiB | 133 MiB | 138 MiB | 113 MiB |

<!-- /bench:contention-linux-amd64 -->

- **Deferred transactions that read before they write** fail most of the time with every driver. In WAL mode such a transaction cannot wait for the write lock: once another writer commits, the snapshot it read is old. Start them with `_txlock=immediate`.
- **With `_txlock=immediate`, or a first statement that writes,** no write of this driver got `database is locked`, and the slowest took 24.9 to 339 ms. Writers of one process wait for each other in a queue, in the order they came, so a write waits for the writes ahead of it and no more. With the other drivers they race for SQLite's lock and sleep longer and longer between tries: most writes get through fast, and a few lose again and again until the busy timeout. mattn had writes fail that way in every such case and modernc in all but one, while most writes waited a few milliseconds. ncruces had 1 fail with 256 goroutines, and none in the other cases.
- **The waits are spread evenly**, so the median is longer with this driver where writers queue: with 2 ms of work in each transaction, 147 ms against 6.0 to 6.5 ms with mattn and modernc, and the 99th percentile 160 ms against 2.6 to 2.9 s.
- **Writes per second** are 15 to 34% higher than mattn's in transactions, 2.5 times with `synchronous=FULL`, and 7 times for autocommit inserts, which group commit merges.
- **The WAL of the other drivers grew to gigabytes** in 30 s on this machine: 4.85 GiB for mattn with autocommit inserts and 2.48 GiB with `_txlock=immediate`, 1.67 to 3.76 GiB for modernc and ncruces. SQLite starts the WAL over only at a moment when no connection reads it, and their 64 writers are all inside SQLite, in a transaction or retrying in the busy handler, so that moment does not come. Nothing is lost, but the file keeps its disk space after the load stops. After 30 s of such inserts and a crash, the first read of mattn's database took 2.2 s with the WAL in the page cache and 33 s without, modernc's 1.7 s and 19 s, against 2.3 ms and 63 ms for this driver (`TestReopenAfterCrash`, see [bench/README.md](../bench/README.md)). This driver queues its writers before they enter SQLite and starts the WAL over each 1000 frames: it stayed under 4 MiB, and reached 160 MiB with deferred transactions, whose 64 overlapping reads keep every reader slot of SQLite taken and so can hold off the start over at the 64 MiB limit (see [architecture.md](architecture.md#a-limit-on-the-length-of-the-wal)). On an Apple M4 with 10 cores mattn's WAL stayed at 12 MiB, so how far it grows depends on the machine.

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

Go 1.27.4, AMD EPYC 7B13 (4 cores, no SMT), Linux 7.0.0-1017-gcp. The one-core run is of commit `b9ab2e5` on 2026-12-02, load average 0.52 before and 1.30 after. The three-core run is of commit `8671819` on 2026-11-20, 0.00 before and 2.42 after. 6 runs each, compared with benchstat (`~` is no difference it can tell from noise). The raw output is in [bench/published/replica/](../bench/published/replica/).

One core (`GOMAXPROCS=1` on core 0, MinIO on core 3):

```
              replica off    replica on
g=8           22.97µ ± 2%    23.17µ ± 1%   +0.87% (p=0.002 n=6)
g=64          21.17µ ± 0%    22.08µ ± 1%   +4.30% (p=0.002 n=6)
geomean       22.05µ         22.62µ        +2.57%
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
Commit `d75c3b2`, Go 1.27.4, Ubuntu clang version 22.1.8 (++20260714015917+ca7933e47d3a-1~exp1~20260714135927.17), AMD EPYC 7B13, Linux 7.0.0-1017-gcp x86_64, GOMAXPROCS 4 of 4 threads, 2026-12-01. The median of 10 runs, ± is its 95% confidence interval. Load average (1, 5, 15 minutes) before: 1.09 1.26 1.50, after: 7.15 5.13 4.10.

**How fast the engine computes.** The time each job takes on one connection to `:memory:`, lower is better. The last column is how much longer liustack/sqlite takes than C:

| Benchmark | SQLite(C) | liustack/sqlite | slower than C |
| :-- | --: | --: | --: |
| Insert 1M rows in one statement | **466 ms** ±3% | 531 ms ±0% | +14% |
| Index 1M texts | **396 ms** ±0% | 404 ms ±1% | +2% |
| Sort 1M texts | **4.10 s** ±1% | 4.72 s ±2% | +15% |
| Average 1M rows in 1000 groups | **314 ms** ±1% | 380 ms ±1% | +21% |
| Join 300k rows to a table of 1M on its key | **77.6 ms** ±1% | 90.0 ms ±2% | +16% |
| Recursive CTE of 2M steps | **440 ms** ±0% | 510 ms ±1% | +16% |
| LIKE and string functions on 1M texts | **84.7 ms** ±1% | 90.6 ms ±1% | +7% |
| Build and read 300k JSON objects | **417 ms** ±0% | 502 ms ±0% | +20% |
| sqrt, sin, log and pow of 1M numbers | **165 ms** ±3% | 197 ms ±0% | +20% |
| 4 FTS5 searches in 200k documents | **2.93 ms** ±1% | 3.41 ms ±1% | +16% |
| geomean | 206 ms | 236 ms | +15% |

**Throughput.** Reads or writes done per second by all threads together, on a file of 100k rows in WAL mode, higher is better:

| Benchmark | SQLite(C) | liustack/sqlite(direct) | liustack/sqlite(database/sql) | mattn(database/sql) |
| :-- | --: | --: | --: | --: |
| 1 thread, each reads one row by key | 188k reads/s ±2% | **363k reads/s** ±2% | 277k reads/s ±2% | 101k reads/s ±1% |
| 8 threads, each reads one row by key | 1154k reads/s ±4% | **1284k reads/s** ±9% | 1001k reads/s ±4% | 431k reads/s ±6% |
| 64 threads, each reads one row by key | 1123k reads/s ±9% | **1337k reads/s** ±5% | 954k reads/s ±6% | 429k reads/s ±7% |
| 1 thread, each reads one row by key, whole file in cache | 234k reads/s ±1% | **677k reads/s** ±3% | 455k reads/s ±3% | 115k reads/s ±1% |
| 8 threads, each reads one row by key, whole file in cache | 1434k reads/s ±9% | **2409k reads/s** ±7% | 1530k reads/s ±4% | 467k reads/s ±4% |
| 64 threads, each reads one row by key, whole file in cache | 1384k reads/s ±10% | **2098k reads/s** ±6% | 1319k reads/s ±8% | 327k reads/s ±4% |
| 8 threads read as above while 8 others write | 1066k reads/s ±10% | 1045k reads/s ±9% | 660k reads/s ±5% | 161k reads/s ±3% |
| 8 threads, each inserts one row, while 8 others read | 1811 writes/s ±63% | 18325 writes/s ±17% | **27410 writes/s** ±7% | 14624 writes/s ±6% |
| 64 threads, each inserts one row, `synchronous=FULL` | 782 writes/s ±3% | 54145 writes/s ±1% | 54149 writes/s ±4% | 804 writes/s ±11% |

<!-- /bench:native-linux-amd64 -->

### darwin/arm64

<!-- bench:native-darwin-arm64 -->
Commit `d75c3b2`, Go 1.27.2, Homebrew clang version 22.1.8, Apple M4, Darwin 24.3.0 arm64, GOMAXPROCS 10 of 10 threads, 2026-12-01. The median of 10 runs, ± is its 95% confidence interval. Load average (1, 5, 15 minutes) before: 2.54 2.86 3.22, after: 9.05 8.36 7.30.

**How fast the engine computes.** The time each job takes on one connection to `:memory:`, lower is better. The last column is how much longer liustack/sqlite takes than C:

| Benchmark | SQLite(C) | liustack/sqlite | slower than C |
| :-- | --: | --: | --: |
| Insert 1M rows in one statement | **189 ms** ±2% | 241 ms ±0% | +28% |
| Index 1M texts | 206 ms ±5% | 215 ms ±2% | +4% |
| Sort 1M texts | **1.58 s** ±4% | 1.76 s ±5% | +11% |
| Average 1M rows in 1000 groups | **151 ms** ±3% | 197 ms ±2% | +30% |
| Join 300k rows to a table of 1M on its key | **35.8 ms** ±1% | 46.5 ms ±1% | +30% |
| Recursive CTE of 2M steps | **198 ms** ±1% | 242 ms ±1% | +22% |
| LIKE and string functions on 1M texts | **46.4 ms** ±2% | 48.0 ms ±1% | +4% |
| Build and read 300k JSON objects | **211 ms** ±1% | 231 ms ±1% | +10% |
| sqrt, sin, log and pow of 1M numbers | **67.4 ms** ±2% | 89.4 ms ±1% | +33% |
| 4 FTS5 searches in 200k documents | **1.26 ms** ±2% | 1.85 ms ±1% | +47% |
| geomean | 94.1 ms | 114 ms | +21% |

**Throughput.** Reads or writes done per second by all threads together, on a file of 100k rows in WAL mode, higher is better:

| Benchmark | SQLite(C) | liustack/sqlite(direct) | liustack/sqlite(database/sql) | mattn(database/sql) |
| :-- | --: | --: | --: | --: |
| 1 thread, each reads one row by key | 665k reads/s ±4% | **1062k reads/s** ±5% | 799k reads/s ±9% | 324k reads/s ±5% |
| 8 threads, each reads one row by key | 833k reads/s ±12% | 1527k reads/s ±11% | 1375k reads/s ±15% | 624k reads/s ±22% |
| 64 threads, each reads one row by key | 772k reads/s ±7% | **1480k reads/s** ±7% | 1216k reads/s ±11% | 585k reads/s ±9% |
| 1 thread, each reads one row by key, whole file in cache | 885k reads/s ±1% | **2060k reads/s** ±5% | 1446k reads/s ±5% | 398k reads/s ±3% |
| 8 threads, each reads one row by key, whole file in cache | 1335k reads/s ±12% | **3800k reads/s** ±9% | 2814k reads/s ±11% | 731k reads/s ±13% |
| 64 threads, each reads one row by key, whole file in cache | 1146k reads/s ±6% | **2831k reads/s** ±11% | 2185k reads/s ±12% | 640k reads/s ±11% |
| 8 threads read as above while 8 others write | 497k reads/s ±17% | 495k reads/s ±12% | 462k reads/s ±7% | 247k reads/s ±10% |
| 8 threads, each inserts one row, while 8 others read | 16595 writes/s ±9% | 75391 writes/s ±8% | 70124 writes/s ±8% | 15322 writes/s ±7% |
| 64 threads, each inserts one row, `synchronous=FULL` | 33899 writes/s ±17% | 544k writes/s ±13% | 516k writes/s ±16% | 42128 writes/s ±7% |

<!-- /bench:native-darwin-arm64 -->

What the tables show:

- **Work inside the engine** takes up to 21% longer than in C on linux and up to 47% on darwin, 15% and 21% in the geometric mean, and within 7% of C for an index build or `LIKE`: the Go assembly the C becomes is close to, but not as good as, what clang makes for the machine. The engine also uses musl's string and math functions, the math ones built without fused multiply-add so that every target gives the same bits, where the C program uses the system's.
- **One reader** is faster than in C: liustack/sqlite(direct) reads 1.6 to 2.9 times as many rows a second. In C each read takes the WAL read lock with `fcntl` and gives it back with another, unless another connection of the process holds it. liustack/sqlite keeps the lock about a millisecond after the last reader leaves, so the next read makes no system call (see `internal/vfs`). A system call costs most on the linux VM.
- **Many readers** on linux read more rows than in C: liustack/sqlite(direct) reads 1.1 to 1.7 times as many. C's readers share the lock without system calls too, so part of the lead of one reader is gone. On darwin it stays further ahead, at 1.8 to 2.8 times: there C's readers spend about half their time waiting on the pthread mutex that guards the WAL locks of the process, which macOS puts to sleep in the kernel when threads contend for it. liustack/sqlite's readers join a lock the process holds with one atomic step, and wait for no mutex.
- **Through `database/sql`** a read takes 11 to 59% more time than liustack/sqlite(direct): that is the work of `database/sql` itself, and with 8 readers or more on linux it leaves liustack/sqlite at 85 to 107% of C. mattn pays the same and a cgo call on top. The connection keeps the statement of a read query, so the query is not prepared again each time (see [docs/architecture.md](architecture.md#statements-kept-for-queries)). A `*sql.Stmt` would take the lock of the `*sql.DB` on every query, even one prepared on a `*sql.Conn`, which is why the benchmark uses none.
- **Readers next to writers** read about as many rows as C's when they call liustack/sqlite directly (98% on linux, where the two intervals overlap, and 100% on darwin), and through `database/sql` 62% on linux and 93% on darwin. The writers beside them insert 10 to 15 times as many rows as C's on linux and 4.2 to 4.5 times on darwin. The more the writers commit, the less the readers read, with any driver: a reader that sees a new commit drops the pages it holds and reads them again (see [busy-cores.md](busy-cores.md#6-how-to-measure-it)). mattn, through `database/sql` too, inserts about half as many rows on linux and reads about a quarter as many.
- **Writes** are where group commit shows: one commit carries many inserts, so with 64 writers and `synchronous=FULL`, where each of C's writers waits for its own fsync, liustack/sqlite inserts 15 to 69 times as many rows. Next to readers it inserts 4.2 to 15 times as many as C.

## What the numbers say

- **Reads** are faster than with cgo: one row by key in about half the time (3.84 µs against 7.15 to 9.33 µs on linux), 100k rows in 35 ms against 55 to 83 ms, a user with its 400 comments in 472 µs against 822 µs to 1.13 ms. A call into the engine is a plain Go call, with no cgo crossing, and a read transaction takes no lock in the kernel when another read of the process is running or just ended (see `internal/vfs`).
- **Many writers** are where group commit shows: from 8 writers up, one commit carries many inserts. At 64 writers an insert costs 3.87 µs against 22 to 32 µs with the other drivers (4 threads). With `synchronous=FULL` the gap grows with the cost of a commit: at 64 writers an insert costs 31.3 µs against 1.45 to 25.0 ms. On the Mac, modernc at 64 writers spends its time in SQLite's busy handler, whose sleeps grow the longer a writer waits. When one file's writes are not enough, [scaling.md](scaling.md) has what limits them and what several files give.
- **Readers next to a writer** (ReadWrite, 4 threads): this driver serves the readers fastest (3.17 µs a read against 5.02 to 8.38 µs) and its writer writes the most (36.2k writes a second, against 26.5k with ncruces and 14.5k with mattn).
- **One writer** (Insert) is close to mattn on both machines. The time goes to the WAL write and the locks SQLite's protocol asks for, the same system calls for every driver.
- **Join and group** (Aggregate), which is all work inside the engine, takes as long as with cgo on linux and 12% longer on darwin: the engine is the same C, compiled by LLVM, and the Go assembly it becomes is close to, but not as good as, what clang makes for the machine.
- **Large text values** are read 9% slower than with mattn on linux (100 rows of 200 KB in 8.92 ms against 8.21 ms) and faster than with modernc and ncruces. On darwin mattn reads them 6% faster, and this driver is as fast as ncruces and faster than modernc.
- **Allocations**: a number is copied straight into the `Scan` destination (`driver.RowsColumnScanner`, Go 1.27), without boxing it in an interface, so a scan allocates half as often as with mattn and modernc.
- **Against SQLite in C**, work inside the engine takes 15% (linux) and 21% (darwin) longer in the geometric mean. One reader is faster than C, as a read makes no system call for its lock. Many readers on linux read more rows than C's calling liustack/sqlite directly, and 85 to 107% through `database/sql`. With group commit, 64 writers insert 15 to 69 times as many rows. Readers next to writers on linux read 98% of C's rows calling liustack/sqlite directly and 62% through `database/sql`, with writers that insert 10 to 15 times as many.
- **Point on linux** includes one `fstat` per query, for every driver: when the WAL is empty, as it is in a fresh copy of the fixture, SQLite reads the size of the database file at the start of each read. A system call costs about 0.8 µs on this VM, which is most of the gap between linux and darwin in that row.

## Running them again

`make bench` on a quiet machine, `benchrun publish` to make a set of `bench/published/`, then `make bench-docs` to write the tables. The steps and the options are in [bench/README.md](../bench/README.md). On a shared machine, pin the single-thread runs to one core (`taskset`, `GOMAXPROCS=1`) and take the parallel runs only when nothing else runs.
