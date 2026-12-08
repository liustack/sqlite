<!-- translatedFrom: 8a63be2654ac -->
# Go SQLite 驱动基准测试：mattn、modernc、ncruces

[English](benchmarks.md) · 简体中文

测试内容、设置和运行方法见 [bench/README.md](../bench/README.md)。简单说：WAL，`synchronous=NORMAL`（`InsertParallelFull` 用 `FULL`），每个基准一个 `*sql.DB`，每次用自己的新文件，所有驱动都核对过相同的设置。有几项照搬 [cvilsmeier/go-sqlite-bench](https://github.com/cvilsmeier/go-sqlite-bench)，每一项都核对读出来的结果。各驱动轮流跑，每轮每个基准各跑一次，每轮换下一个驱动先跑，这样机器上的其他负载对大家的影响一样。每格是各轮的中位数，`±` 是它的 95% 置信区间。每行最好的那个，区间和别的驱动都不重叠时才加粗。表格由 `bench/cmd/benchrun` 从 `bench/published/` 生成，不手写。

| 驱动 | 版本 | 构建方式 |
| --- | --- | --- |
| 本驱动 | 见每节的提交 | C 编译成 Go 汇编，`CGO_ENABLED=0` |
| mattn/go-sqlite3 | v1.14.52 | cgo |
| modernc.org/sqlite | v1.61.1 | C 翻译成 Go |
| ncruces/go-sqlite3 | v0.36.0 | SQLite 先编成 wasm，再由 wasm2go 翻译成 Go |

## linux/amd64

一台 Google Cloud 虚拟机（t2d-standard-4），AMD EPYC 7B13，4 个核，每核一个线程。它上面系统调用很慢（`getppid` 要 415 ns），所以凡是加锁、写文件的操作都比台式机贵。磁盘是虚拟机的持久磁盘：一次带 fsync 的提交约 1.3 到 1.4 ms。

### 单线程

`GOMAXPROCS=1`，绑在一个核上。并发场景的 goroutine 在上面轮流跑。

<!-- bench:linux-amd64-1thread -->
提交 `964ffa9`，Go 1.27.4，AMD EPYC 7B13，Linux 7.0.0-1018-gcp x86_64，GOMAXPROCS 1，共 1 个线程，2026-12-08。取 6 轮的中位数，± 是它的 95% 置信区间。负载（1、5、15 分钟）开始前 0.27 0.79 0.92，结束后 1.19 1.20 1.11。

每次操作的耗时，越低越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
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
| 几何平均 | 216 µs | 407 µs | 491 µs | 395 µs |

速率，越高越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Large/size=50k | 2201 MB/s ±4% | 2368 MB/s ±6% | 2046 MB/s ±4% | 2127 MB/s ±2% |
| Large/size=200k | 2170 MB/s ±2% | **2398 MB/s** ±2% | 2131 MB/s ±1% | 2149 MB/s ±1% |
| ReadWrite | 5335 writes/s ±44% | 3957 writes/s ±40% | 6696 writes/s ±28% | 5261 writes/s ±14% |

每次操作的内存分配次数，越低越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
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

### 全部 4 个核

机器上没有别的任务。只跑用多个 goroutine 的场景。

<!-- bench:linux-amd64-4threads -->
提交 `964ffa9`，Go 1.27.4，AMD EPYC 7B13，Linux 7.0.0-1018-gcp x86_64，GOMAXPROCS 4，共 4 个线程，2026-12-08。取 6 轮的中位数，± 是它的 95% 置信区间。负载（1、5、15 分钟）开始前 0.26 0.88 1.00，结束后 2.49 2.08 1.57。

每次操作的耗时，越低越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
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
| 几何平均 | 122 µs | 454 µs | 524 µs | 319 µs |

速率，越高越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| ReadWrite | **39070 writes/s** ±9% | 15084 writes/s ±8% | 4560 writes/s ±13% | 26590 writes/s ±6% |

每次操作的内存分配次数，越低越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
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
提交 `006a452`，Go 1.27.2，Apple M4，Darwin 24.3.0 arm64，GOMAXPROCS 10，共 10 个线程，2026-12-06。取 10 轮的中位数，± 是它的 95% 置信区间。负载（1、5、15 分钟）开始前 2.54 3.73 3.21，结束后 4.95 4.33 3.85。

每次操作的耗时，越低越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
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
| 几何平均 | 49.4 µs | 94.0 µs | 170 µs | 111 µs |

速率，越高越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Large/size=50k | 5921 MB/s ±2% | 6162 MB/s ±7% | 5489 MB/s ±2% | 5701 MB/s ±7% |
| Large/size=200k | 5714 MB/s ±2% | 5926 MB/s ±6% | 5169 MB/s ±9% | 5513 MB/s ±4% |
| ReadWrite | **45167 writes/s** ±6% | 16320 writes/s ±4% | 27791 writes/s ±4% | 19736 writes/s ±2% |

每次操作的内存分配次数，越低越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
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

## 很多写者同时写

`bench/contention_test.go` 里的 `TestContention` 让 64 或 256 个 goroutine 同时写，每个驱动每项跑 30 秒，每个驱动的 `busy_timeout` 都是 5 秒，数一数有多少次写报了 `database is locked`。转账是一个事务，先读两行再改它们。事务里做的事，是程序拿着写锁在事务里花的时间，就像程序在两条语句之间算点东西。每一项都检查余额加起来没变。`benchrun contention` 在每个驱动上跑它（见 [bench/README.md](../bench/README.md)）。

<!-- bench:contention-linux-amd64 -->
提交 `964ffa9`，Go 1.27.4，cgo with gcc (Ubuntu 15.2.0-16ubuntu1) 15.2.0，AMD EPYC 7B13，Linux 7.0.0-1018-gcp x86_64，GOMAXPROCS 4，共 4 个线程，2026-12-08。负载（1、5、15 分钟）开始前 0.24 2.32 2.96，结束后 2.96 2.51 2.59。

**最慢的一次写**（一个事务，或一条自动提交的语句），以及每项 30 秒里有多少次写报 `database is locked`：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 17.9 ms | 5.14 s | 2.73 s | 97.6 ms |
| 事务，64 个 goroutine，deferred | 803 ms，6016243 次锁错误 | 1.28 s，3476738 次锁错误 | 45.2 ms，1788867 次锁错误 | 1.32 s，2594516 次锁错误 |
| 事务，64 个 goroutine，`_txlock=immediate` | 24.5 ms | 4.83 s，2 次锁错误 | 3.83 s | 193 ms |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 167 ms | 4.94 s，25 次锁错误 | 5.01 s，114 次锁错误 | 2.03 s |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 160 ms | 4.94 s，33 次锁错误 | 5.01 s，22 次锁错误 | 1.78 s |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 98.9 ms | 5.01 s，277 次锁错误 | 5.02 s，237 次锁错误 | 4.10 s |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 318 ms | 5.01 s，269 次锁错误 | 5.04 s，211 次锁错误 | 4.64 s |

**每秒完成的写**，所有 goroutine 加起来：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 325k writes/s | 48972 writes/s | 34038 writes/s | 29882 writes/s |
| 事务，64 个 goroutine，deferred | 4564 writes/s | 3694 writes/s | 1693 writes/s | 1615 writes/s |
| 事务，64 个 goroutine，`_txlock=immediate` | 19073 writes/s | 14023 writes/s | 9681 writes/s | 9491 writes/s |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 438 writes/s | 366 writes/s | 384 writes/s | 366 writes/s |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 434 writes/s | 367 writes/s | 366 writes/s | 359 writes/s |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 1757 writes/s | 747 writes/s | 740 writes/s | 1675 writes/s |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 865 writes/s | 698 writes/s | 722 writes/s | 665 writes/s |

**WAL 最大到多大**。WAL 一直涨，说明检查点拷回去的比写进来的少，剩下那部分写入还没付出代价：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 3.96 MiB | 5.69 GiB | 3.95 GiB | 3.47 GiB |
| 事务，64 个 goroutine，deferred | 128 MiB | 696 MiB | 322 MiB | 295 MiB |
| 事务，64 个 goroutine，`_txlock=immediate` | 3.93 MiB | 2.60 GiB | 1.80 GiB | 1.77 GiB |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 3.93 MiB | 70.2 MiB | 50.2 MiB | 70.7 MiB |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 3.94 MiB | 105 MiB | 79.6 MiB | 112 MiB |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 3.93 MiB | 4.17 MiB | 6.24 MiB | 3.98 MiB |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 3.93 MiB | 134 MiB | 139 MiB | 129 MiB |

<!-- /bench:contention-linux-amd64 -->

- **先读后写的 deferred 事务**在每个驱动上大多数都失败。WAL 模式下这种事务不能等写锁：别的写者一提交，它读到的快照就旧了。这种事务用 `_txlock=immediate` 开始。
- **用 `_txlock=immediate`，或者第一条语句就写**，本驱动没有一次写报 `database is locked`，最慢的一次 24.5 到 318 ms。同一个进程里的写者按到达顺序排队，一次写只等排在它前面的写。别的驱动里写者去抢 SQLite 的锁，两次尝试之间睡得越来越久：大多数写很快就过去了，少数几次一输再输，直到 busy timeout。mattn 和 modernc 各有一个场景没有写这样失败，其余场景都有，而大多数写只等了几毫秒。ncruces 一次也没有。
- **等待分得均匀**，所以写者排队时本驱动的中位数更长：每个事务里做 2 ms 的事时，中位数 146 ms，mattn 和 modernc 5.2 到 6.8 ms，第 99 百分位 160 ms，它们 2.3 到 2.5 秒。
- **每秒完成的写**：事务比 mattn 多 18% 到 36%，`synchronous=FULL` 下是 2.4 倍，自动提交的插入是 6.6 倍，因为组提交把它们合成一次提交。
- **别的驱动的 WAL 涨到了几 GB**，在这台机器上 30 秒内：mattn 自动提交插入时 5.69 GiB，`_txlock=immediate` 时 2.60 GiB，modernc 和 ncruces 1.77 到 3.95 GiB。SQLite 只在没有连接读 WAL 的那一刻把它从头写，而它们的 64 个写者全在 SQLite 里面，要么在事务中，要么在 busy handler 里重试，这一刻等不来。数据不会丢，但负载停了文件也不缩，一直占着磁盘。这样插入 30 秒后崩溃，再打开时第一次读，mattn 的库在 WAL 已进页缓存时要 2.2 秒，不在时 33 秒，modernc 是 1.7 秒和 19 秒，本驱动是 2.3 ms 和 63 ms（`TestReopenAfterCrash`，见 [bench/README.md](../bench/README.md)）。本驱动在写者进 SQLite 之前就让它们排队，每 1000 帧把 WAL 从头写：WAL 一直不到 4 MiB，deferred 事务时到了 128 MiB，因为 64 个叠在一起的读占满了 SQLite 的读者槽，到 64 MiB 上限时从头写可能失败（见 [architecture.zh-CN.md](architecture.zh-CN.md#wal-长度的上限)）。在 10 核的 Apple M4 上 mattn 的 WAL 只到 12 MiB，所以涨到多大取决于机器。

### 在 Windows 上

同一个测试跑在 GitHub 的 Windows runner 上，`windows-2025`（x64）和 `windows-11-arm`（Arm），每种架构所有驱动在同一台 runner 上跑，由 `bench-windows` 工作流运行（见 [bench/README.md](../bench/README.md)）。mattn 的 cgo 在 x64 上用 runner 自带的 MinGW gcc 编译，在 Arm 上用 llvm-mingw，因为 Arm runner 的 gcc 只能编出 x86-64。x64 上数据库放在 runner 的工作盘上：它的系统盘在一个 job 的某几分钟里刷一次盘要等好几秒，这几秒落在当时正在跑的那个驱动头上。这些 runner 是共享的虚拟机，时间在两次运行之间比上面那台 linux 机器波动大。要看的是 `database is locked` 的次数。

<!-- bench:contention-windows-amd64 -->
提交 `d75c3b2`，Go 1.27.4，cgo with gcc (x86_64-posix-seh-rev1, Built by MinGW-Builds project) 15.2.0，INTEL(R) XEON(R) PLATINUM 8573C，Windows 10.0.26100.33828 amd64，GOMAXPROCS 4，共 4 个线程，2026-12-01。

**最慢的一次写**（一个事务，或一条自动提交的语句），以及每项 30 秒里有多少次写报 `database is locked`：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 394 ms | 5.62 s，19 次锁错误 | 5.21 s，35 次锁错误 | 184 ms |
| 事务，64 个 goroutine，deferred | 796 ms，4002092 次锁错误 | 1.99 s，2332760 次锁错误 | 76.4 ms，403372 次锁错误 | 945 ms，2359655 次锁错误 |
| 事务，64 个 goroutine，`_txlock=immediate` | 35.0 ms | 5.50 s，107 次锁错误 | 5.02 s，103 次锁错误 | 1.03 s |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 180 ms | 5.52 s，292 次锁错误 | 5.03 s，322 次锁错误 | 4.45 s，4 次锁错误 |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 206 ms | 5.53 s，260 次锁错误 | 5.02 s，301 次锁错误 | 4.73 s |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 134 ms | 5.50 s，199 次锁错误 | 5.02 s，269 次锁错误 | 1.36 s |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 434 ms | 5.58 s，1193 次锁错误 | 5.02 s，1205 次锁错误 | 4.90 s，14 次锁错误 |

**每秒完成的写**，所有 goroutine 加起来：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 253k writes/s | 41790 writes/s | 38171 writes/s | 25587 writes/s |
| 事务，64 个 goroutine，deferred | 2827 writes/s | 4299 writes/s | 1711 writes/s | 1668 writes/s |
| 事务，64 个 goroutine，`_txlock=immediate` | 10834 writes/s | 14911 writes/s | 13228 writes/s | 12038 writes/s |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 398 writes/s | 396 writes/s | 414 writes/s | 439 writes/s |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 389 writes/s | 394 writes/s | 413 writes/s | 435 writes/s |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 2597 writes/s | 3546 writes/s | 3165 writes/s | 2650 writes/s |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 641 writes/s | 634 writes/s | 742 writes/s | 711 writes/s |

**WAL 最大到多大**。WAL 一直涨，说明检查点拷回去的比写进来的少，剩下那部分写入还没付出代价：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 3.96 MiB | 14.0 MiB | 14.4 MiB | 29.0 MiB |
| 事务，64 个 goroutine，deferred | 224 MiB | 779 MiB | 322 MiB | 313 MiB |
| 事务，64 个 goroutine，`_txlock=immediate` | 3.93 MiB | 7.51 MiB | 7.58 MiB | 7.07 MiB |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 3.93 MiB | 3.98 MiB | 4.16 MiB | 4.18 MiB |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 3.94 MiB | 4.02 MiB | 4.04 MiB | 5.73 MiB |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 3.93 MiB | 3.94 MiB | 3.95 MiB | 4.17 MiB |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 3.93 MiB | 4.04 MiB | 4.05 MiB | 4.83 MiB |

<!-- /bench:contention-windows-amd64 -->

<!-- bench:contention-windows-arm64 -->
提交 `d75c3b2`，Go 1.27.4，cgo with clang version 23.1.5 (https://github.com/llvm/llvm-project.git 392dfff97d29b59d77e5cac6d4b6ef2585fe7117)，Cobalt 100，Windows 10.0.26200.9974 arm64，GOMAXPROCS 4，共 4 个线程，2026-12-01。

**最慢的一次写**（一个事务，或一条自动提交的语句），以及每项 30 秒里有多少次写报 `database is locked`：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 36.2 ms | 5.49 s，6 次锁错误 | 5.05 s，4 次锁错误 | 161 ms |
| 事务，64 个 goroutine，deferred | 1.41 s，4493488 次锁错误 | 1.87 s，2914808 次锁错误 | 20.8 ms，508268 次锁错误 | 1.41 s，3246278 次锁错误 |
| 事务，64 个 goroutine，`_txlock=immediate` | 162 ms | 5.52 s，145 次锁错误 | 5.02 s，111 次锁错误 | 728 ms |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 172 ms | 5.59 s，233 次锁错误 | 5.02 s，336 次锁错误 | 5.00 s，209 次锁错误 |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 172 ms | 5.57 s，243 次锁错误 | 5.03 s，331 次锁错误 | 4.97 s，209 次锁错误 |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 50.1 ms | 5.54 s，228 次锁错误 | 5.02 s，91 次锁错误 | 850 ms |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 412 ms | 5.62 s，1048 次锁错误 | 5.02 s，1222 次锁错误 | 4.41 s |

**每秒完成的写**，所有 goroutine 加起来：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 274k writes/s | 40096 writes/s | 33214 writes/s | 18597 writes/s |
| 事务，64 个 goroutine，deferred | 1408 writes/s | 4643 writes/s | 2266 writes/s | 1196 writes/s |
| 事务，64 个 goroutine，`_txlock=immediate` | 9636 writes/s | 13784 writes/s | 10720 writes/s | 10333 writes/s |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 405 writes/s | 404 writes/s | 422 writes/s | 400 writes/s |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 402 writes/s | 400 writes/s | 421 writes/s | 399 writes/s |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 2883 writes/s | 3458 writes/s | 2922 writes/s | 2749 writes/s |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 660 writes/s | 663 writes/s | 798 writes/s | 687 writes/s |

**WAL 最大到多大**。WAL 一直涨，说明检查点拷回去的比写进来的少，剩下那部分写入还没付出代价：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 3.95 MiB | 12.2 MiB | 12.5 MiB | 25.8 MiB |
| 事务，64 个 goroutine，deferred | 143 MiB | 844 MiB | 426 MiB | 218 MiB |
| 事务，64 个 goroutine，`_txlock=immediate` | 3.93 MiB | 8.94 MiB | 5.25 MiB | 6.37 MiB |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 3.93 MiB | 3.96 MiB | 3.96 MiB | 4.00 MiB |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 3.94 MiB | 3.98 MiB | 4.01 MiB | 4.58 MiB |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 3.93 MiB | 3.94 MiB | 3.99 MiB | 4.66 MiB |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 3.93 MiB | 3.98 MiB | 4.10 MiB | 5.87 MiB |

<!-- /bench:contention-windows-arm64 -->

- **用 `_txlock=immediate`，或者第一条语句就写**，本驱动在 x64 和 Arm 上都没有一次写报 `database is locked`，最慢的一次 35.0 到 434 ms。mattn 和 modernc 在每一项这样的场景里都有写因此失败，ncruces 有三项：x64 上 256 个 goroutine 时（14 次），每个事务里做 2 ms 的事时（x64 上 4 次，Arm 上两项各 209 次）。
- **短事务在 Windows 上比 mattn 慢。**用 `_txlock=immediate` 且事务里不做事时，本驱动在 x64 上每秒 10834 次，Arm 上 9636 次，mattn 是 14911 和 13784 次，而在 linux 上本驱动比 mattn 多（17924 对 13353）。本驱动的写者按顺序轮流拿锁，所以几乎每个事务都在一个没做上一次提交的连接上跑，SQLite 会丢掉这个连接的页缓存，把页重新读一遍，这在 Windows 上比 linux 上贵。用 mattn 时，刚提交的连接接着写，别的连接在 SQLite 的 busy handler 里睡着，所以它的缓存一直是热的，它在 x64 上有 107 次写、Arm 上有 145 次写报了 `database is locked`。事务里做 1 或 2 ms 的事时几个驱动持平：x64 上本驱动每秒 389 到 641 次写，mattn 394 到 634 次，Arm 上 402 到 660 次对 400 到 663 次。
- **自动提交的插入**由组提交合并，仍然最多：x64 上每秒 253k 次，Arm 上 274k 次，mattn 是 41790 和 40096 次。
- **别的驱动的 WAL** 在插入用例里到了 12.2 到 29.0 MiB，本驱动 4 MiB：这一轮这两台 runner 的盘都快，上面 linux 那台机器上同一用例到了几 GB。用 deferred 事务时，本驱动的 WAL 在 x64 上到了 224 MiB，在 Arm 上到了 143 MiB，别的驱动 218 到 844 MiB（见 [wal-growth.zh-CN.md](wal-growth.zh-CN.md)）。

## 复制

[复制](replication.zh-CN.md)在程序里复制每次提交，所以 CPU 花在程序自己的进程里。`replica` 里的 `BenchmarkGroupCommit` 让 8 个或 64 个 goroutine 同时插入，每次一行（WAL，`synchronous=NORMAL`），分别关掉和打开复制。存储是同一台机器另一个核上的 MinIO，它的开销不落在基准的核上，就像存储在别的机器上时一样。

Go 1.27.4，AMD EPYC 7B13（4 核，没有超线程），Linux 7.0.0-1017-gcp。单核这组是提交 `a3d6bc1`，2026-12-02，负载开始前 0.00，结束后 1.22。三核这组是提交 `8671819`，2026-11-20，开始前 0.00，结束后 2.42。每组跑 6 轮，用 benchstat 比较（`~` 表示和噪声分不开）。原始输出在 [bench/published/replica/](../bench/published/replica/)。

单核（`GOMAXPROCS=1`，在核 0 上，MinIO 在核 3）：

```
              关复制          开复制
g=8           23.82µ ± 2%    24.15µ ± 1%   +1.39% (p=0.002 n=6)
g=64          22.08µ ± 1%    23.13µ ± 0%   +4.78% (p=0.002 n=6)
geomean       22.93µ         23.64µ        +3.07%
```

三核（`GOMAXPROCS=3`，在核 0 到 2 上，MinIO 在核 3）：

```
              关复制          开复制
g=8           12.20µ ±  2%   12.33µ ±  2%        ~ (p=0.180 n=6)
g=64           4.154µ ± 4%    4.098µ ± 10%       ~ (p=0.937 n=6)
geomean        7.118µ         7.107µ        -0.15%
```

也就是说，开复制后每次插入多花约 5%，三核上看不出差别。用 MinIO 二进制自己跑一遍，把它绑在基准以外的核上（linux 上 `MINIO` 可以指向一个执行 `taskset -c 3 minio "$@"` 的脚本，测试本身用 `taskset -c 0` 跑）：

```sh
MINIO=<minio> go test ./replica -run '^$' -bench GroupCommit -benchtime 3s -count 6
```

## 和 C 版 SQLite 比

同一份 SQLite 3.54.1，用 `engine/sqlite.c` 里的编译选项，由 clang `-O2` 编成直接调用 C API 的 C 程序。负载和四列各是什么见 [bench/README.md](../bench/README.md#against-sqlite-in-c)。简单说：SQLite(C) 和 liustack/sqlite(直接调用) 把每条语句编译一次，反复执行，直接调 C API 或驱动本身。两列 (database/sql) 像普通程序一样读写：每个读者一个 `*sql.Conn`，用 `QueryRowContext`，每次写用 `db.Exec`。mattn 通过 cgo 跑 SQLite 的 C。

### linux/amd64

<!-- bench:native-linux-amd64 -->
提交 `964ffa9`，Go 1.27.4，clang version 22.1.8 (https://github.com/llvm/llvm-project ca7933e47d3a3451d81e72ac174dcb5aa28b59d1)，AMD EPYC 7B13，Linux 7.0.0-1018-gcp x86_64，GOMAXPROCS 4，共 4 个线程，2026-12-08。取 10 轮的中位数，± 是它的 95% 置信区间。负载（1、5、15 分钟）开始前 0.28 1.34 1.36，结束后 5.92 4.43 3.65。

**引擎计算速度**：每项工作在一条连接、`:memory:` 上花的时间，越短越好。最后一列是 liustack/sqlite 比 C 多花的时间：

| 基准 | SQLite(C) | liustack/sqlite | 比 C 慢 |
| :-- | --: | --: | --: |
| 一条语句插入 100 万行 | **462 ms** ±2% | 508 ms ±1% | +10% |
| 给 100 万个文本建索引 | **391 ms** ±0% | 397 ms ±0% | +2% |
| 排序 100 万个文本 | **3.89 s** ±2% | 4.46 s ±1% | +15% |
| 100 万行分 1000 组求平均 | **312 ms** ±1% | 376 ms ±2% | +20% |
| 30 万行按主键连 100 万行的表 | **75.8 ms** ±1% | 86.8 ms ±3% | +14% |
| 递归 CTE 走 200 万步 | 455 ms ±1% | 473 ms ±3% | +4% |
| 100 万个文本做 LIKE 和字符串函数 | **84.7 ms** ±1% | 88.4 ms ±1% | +4% |
| 生成并读取 30 万个 JSON 对象 | **417 ms** ±1% | 492 ms ±0% | +18% |
| 100 万个数算 sqrt、sin、log、pow | **161 ms** ±3% | 196 ms ±1% | +21% |
| 20 万篇文档里做 4 次 FTS5 搜索 | **2.92 ms** ±1% | 3.38 ms ±2% | +16% |
| 几何平均 | 204 ms | 229 ms | +12% |

**吞吐量**：所有线程加起来每秒完成多少次读或写，文件是 WAL 模式、10 万行，越高越好：

| 基准 | SQLite(C) | liustack/sqlite(直接调用) | liustack/sqlite(database/sql) | mattn(database/sql) |
| :-- | --: | --: | --: | --: |
| 1 个线程，每次按主键读一行 | 195k reads/s ±0% | **371k reads/s** ±2% | 289k reads/s ±2% | 104k reads/s ±2% |
| 8 个线程，每次按主键读一行 | 1184k reads/s ±4% | **1308k reads/s** ±1% | 993k reads/s ±5% | 439k reads/s ±2% |
| 64 个线程，每次按主键读一行 | 1145k reads/s ±7% | **1311k reads/s** ±3% | 947k reads/s ±2% | 442k reads/s ±2% |
| 1 个线程，每次按主键读一行，整个文件在缓存里 | 244k reads/s ±1% | **755k reads/s** ±4% | 487k reads/s ±4% | 116k reads/s ±2% |
| 8 个线程，每次按主键读一行，整个文件在缓存里 | 1576k reads/s ±4% | **2411k reads/s** ±3% | 1515k reads/s ±5% | 462k reads/s ±2% |
| 64 个线程，每次按主键读一行，整个文件在缓存里 | 1411k reads/s ±7% | **2149k reads/s** ±2% | 1317k reads/s ±5% | 336k reads/s ±4% |
| 8 个线程照上面读，同时另有 8 个线程在写 | 1010k reads/s ±4% | 1022k reads/s ±3% | 650k reads/s ±3% | 168k reads/s ±2% |
| 8 个线程，每次插入一行，同时另有 8 个线程在读 | 2658 writes/s ±36% | 18123 writes/s ±20% | **28051 writes/s** ±7% | 15004 writes/s ±5% |
| 64 个线程，每次插入一行，`synchronous=FULL` | 792 writes/s ±3% | 54854 writes/s ±4% | 54632 writes/s ±5% | 818 writes/s ±4% |

<!-- /bench:native-linux-amd64 -->

### darwin/arm64

<!-- bench:native-darwin-arm64 -->
提交 `0ac77f8`，Go 1.27.2，Homebrew clang version 22.1.8，Apple M4，Darwin 24.3.0 arm64，GOMAXPROCS 10，共 10 个线程，2026-12-06。取 10 轮的中位数，± 是它的 95% 置信区间。负载（1、5、15 分钟）开始前 1.38 1.52 1.62，结束后 11.38 8.43 6.57。

**引擎计算速度**：每项工作在一条连接、`:memory:` 上花的时间，越短越好。最后一列是 liustack/sqlite 比 C 多花的时间：

| 基准 | SQLite(C) | liustack/sqlite | 比 C 慢 |
| :-- | --: | --: | --: |
| 一条语句插入 100 万行 | **190 ms** ±4% | 242 ms ±4% | +27% |
| 给 100 万个文本建索引 | 209 ms ±4% | 213 ms ±3% | +2% |
| 排序 100 万个文本 | **1.56 s** ±3% | 1.74 s ±5% | +12% |
| 100 万行分 1000 组求平均 | **148 ms** ±2% | 195 ms ±2% | +31% |
| 30 万行按主键连 100 万行的表 | **36.0 ms** ±1% | 46.4 ms ±1% | +29% |
| 递归 CTE 走 200 万步 | **199 ms** ±2% | 242 ms ±1% | +21% |
| 100 万个文本做 LIKE 和字符串函数 | 46.7 ms ±2% | 47.9 ms ±1% | +3% |
| 生成并读取 30 万个 JSON 对象 | **210 ms** ±1% | 231 ms ±0% | +10% |
| 100 万个数算 sqrt、sin、log、pow | **67.2 ms** ±1% | 89.0 ms ±1% | +32% |
| 20 万篇文档里做 4 次 FTS5 搜索 | **1.26 ms** ±2% | 1.84 ms ±1% | +46% |
| 几何平均 | 94.1 ms | 113 ms | +21% |

**吞吐量**：所有线程加起来每秒完成多少次读或写，文件是 WAL 模式、10 万行，越高越好：

| 基准 | SQLite(C) | liustack/sqlite(直接调用) | liustack/sqlite(database/sql) | mattn(database/sql) |
| :-- | --: | --: | --: | --: |
| 1 个线程，每次按主键读一行 | 673k reads/s ±5% | **1032k reads/s** ±7% | 821k reads/s ±7% | 329k reads/s ±8% |
| 8 个线程，每次按主键读一行 | 917k reads/s ±2% | **1672k reads/s** ±4% | 1516k reads/s ±3% | 773k reads/s ±12% |
| 64 个线程，每次按主键读一行 | 775k reads/s ±6% | **1565k reads/s** ±3% | 1361k reads/s ±7% | 670k reads/s ±9% |
| 1 个线程，每次按主键读一行，整个文件在缓存里 | 889k reads/s ±2% | **2051k reads/s** ±2% | 1438k reads/s ±1% | 394k reads/s ±3% |
| 8 个线程，每次按主键读一行，整个文件在缓存里 | 1416k reads/s ±8% | **3909k reads/s** ±2% | 3031k reads/s ±8% | 879k reads/s ±11% |
| 64 个线程，每次按主键读一行，整个文件在缓存里 | 1183k reads/s ±5% | **3180k reads/s** ±6% | 2562k reads/s ±7% | 749k reads/s ±10% |
| 8 个线程照上面读，同时另有 8 个线程在写 | 594k reads/s ±6% | 608k reads/s ±3% | 565k reads/s ±5% | 315k reads/s ±7% |
| 8 个线程，每次插入一行，同时另有 8 个线程在读 | 18017 writes/s ±3% | 79068 writes/s ±4% | 74260 writes/s ±8% | 18199 writes/s ±5% |
| 64 个线程，每次插入一行，`synchronous=FULL` | 31494 writes/s ±16% | 557k writes/s ±2% | 546k writes/s ±3% | 40805 writes/s ±7% |

<!-- /bench:native-darwin-arm64 -->

从表里能看出：

- **引擎内部的计算**在 linux 上最多比 C 多花 21% 的时间，在 darwin 上最多 46%，几何平均分别是 12% 和 21%，建索引和 `LIKE` 与 C 相差不超过 4%：C 编成的 Go 汇编接近 clang 为本机生成的代码，但不如它。引擎用的还是 musl 的字符串和数学函数，数学函数编译时不开 fused multiply-add，这样每个平台算出的每一位都相同，而 C 程序用的是系统自带的。
- **单个读者**比 C 快：liustack/sqlite(直接调用) 每秒读的行数是 C 的 1.5 到 3.1 倍。C 里每次读都要用一次 `fcntl` 拿 WAL 的读锁，再用一次还回去，除非进程里另一个连接正拿着。liustack/sqlite 在最后一个读者离开后把锁多留约一毫秒，下一次读就不用系统调用（见 `internal/vfs`）。linux 虚拟机上系统调用最贵。
- **多个读者**在 linux 上读的行数比 C 多：liustack/sqlite(直接调用) 是 C 的 1.1 到 1.5 倍。这时 C 的读者之间共用读锁，也不用系统调用，所以单个读者时的优势少了一部分。darwin 上领先得更多，是 C 的 1.8 到 2.8 倍：那里 C 的读者约一半时间在等进程里管 WAL 锁的那把 pthread 互斥锁，几个线程一抢，macOS 就让它们进内核睡眠。liustack/sqlite 的读者只用一步原子操作加入进程已经拿着的锁，不等任何互斥锁。
- **通过 `database/sql`** 读比 liustack/sqlite(直接调用) 多花 10% 到 64% 的时间，差的是 `database/sql` 自己的开销，linux 上 8 个以上读者时这让 liustack/sqlite 是 C 的 83% 到 96%。mattn 也要付这份开销，外加一次 cgo 调用。连接会留着读查询的语句，所以每次查询不用重新编译（见 [docs/architecture.zh-CN.md](architecture.zh-CN.md#查询的语句留着复用)）。用 `*sql.Stmt` 的话每次查询都要拿 `*sql.DB` 的锁，在 `*sql.Conn` 上准备的也一样，所以基准里不用它。
- **读者旁边有写者**时，直接调用 liustack/sqlite 读出的行数和 C 差不多（linux 上是 C 的 101%，两边的区间有重叠，darwin 上 102%），通过 `database/sql` 在 linux 上是 64%，darwin 上 95%。旁边的写者插入的行数在 linux 上是 C 的 6.8 到 11 倍，darwin 上 4.1 到 4.4 倍。写者提交得越多，读者读得越少，换哪个驱动都一样：读者看到新的提交，就把手上的页丢掉重新读（见 [busy-cores.zh-CN.md](busy-cores.zh-CN.md#6-怎么量)）。mattn 同样通过 `database/sql`，在 linux 上插入的行数约是本驱动的一半，读的行数约四分之一。
- **写**是组提交起作用的地方：一次提交带上很多次插入，所以 64 个写者加 `synchronous=FULL` 时（C 的每个写者都要等自己的 fsync），liustack/sqlite 插入的行数是 C 的 17 到 69 倍。有读者在旁边时是 C 的 4.1 到 11 倍。

## 数字说明了什么

- **读**比 cgo 快：按主键读一行用一半左右的时间（linux 上 3.83 µs，别的驱动 7.13 到 9.27 µs），读 10 万行 34 ms，别的 55 到 80 ms，查一个用户和他的 400 条评论 481 µs，别的 828 µs 到 1.13 ms。调用引擎就是普通的 Go 调用，不用跨 cgo，而且同进程里另一个读正在进行或刚结束时，读事务不在内核里加锁（见 `internal/vfs`）。
- **多个写者**是组提交显出效果的地方：从 8 个写者起，一次提交带上许多条插入。64 个写者时每条插入 3.56 µs，别的驱动 22.5 到 29.5 µs（4 线程）。`synchronous=FULL` 下提交越贵差距越大：64 个写者时每条插入 31.6 µs，别的驱动 1.47 到 32.0 ms。在 Mac 上，modernc 在 64 个写者时把时间花在 SQLite 的忙等处理里，写者等得越久，它每次睡得越长。一个文件的写入不够用时，[scaling.zh-CN.md](scaling.zh-CN.md) 讲了是什么限制了它，以及多个文件能带来什么。
- **写者旁边的读者**（ReadWrite，4 线程）：本驱动给读者的服务最快（每次读 2.65 µs，别的 4.55 到 7.24 µs），写者也写得最多（每秒 3.91 万次，ncruces 2.66 万次，mattn 1.51 万次）。
- **单个写者**（Insert）两台机器上都和 mattn 接近。时间花在写 WAL 和 SQLite 协议要求的加锁上，每个驱动的系统调用都一样。
- **连表加分组**（Aggregate）全是引擎内部的计算，在 linux 上和 cgo 用时一样，在 darwin 上多用 12%：引擎是同一份 C，由 LLVM 编译，变成的 Go 汇编接近 clang 为本机生成的代码，但还不如它。
- **大文本**在 linux 上比 mattn 慢 11%（100 行 200 KB 的文本 9.22 ms，mattn 8.34 ms），比 modernc 和 ncruces 快。darwin 上 mattn 读得快 4%，本驱动和 ncruces 一样快，比 modernc 快。
- **内存分配**：数字直接拷进 `Scan` 的目标（`driver.RowsColumnScanner`，Go 1.27），不装进接口，所以扫描的分配次数是 mattn 和 modernc 的一半。
- **和 C 版 SQLite 比**，引擎内部的计算几何平均多花 12%（linux）和 21%（darwin）的时间。单个读者比 C 快，因为读不用为锁做系统调用。linux 上多个读者直接调用 liustack/sqlite 时读的行数比 C 多，通过 `database/sql` 是 C 的 83% 到 96%。64 个写者靠组提交插入的行数是 C 的 17 到 69 倍。linux 上读者旁边有写者时，直接调用读的行数是 C 的 101%，通过 `database/sql` 是 64%，写者插入的行数是 C 的 6.8 到 11 倍。
- **linux 上的 Point** 每次查询都含一次 `fstat`，每个驱动都一样：WAL 为空时（夹具刚拷出来就是这样），SQLite 在每次读开始时读一次数据库文件的大小。这台虚拟机上一次系统调用约 0.8 µs，这一行 linux 和 darwin 的差距大半来自这里。

## 自己再跑一遍

在安静的机器上 `make bench`，用 `benchrun publish` 生成 `bench/published/` 里的一组数据，再 `make bench-docs` 写出表格。步骤和选项见 [bench/README.md](../bench/README.md)。在共用机器上，单线程的测试绑到一个核上跑（`taskset`、`GOMAXPROCS=1`），并发的测试只在没有别的任务时跑。
