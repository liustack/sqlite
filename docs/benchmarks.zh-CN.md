<!-- translatedFrom: 1c822a8633a0 -->
# 基准测试

[English](benchmarks.md) · 简体中文

测试内容、设置和运行方法见 [bench/README.md](../bench/README.md)。简单说：WAL，`synchronous=NORMAL`（`InsertParallelFull` 用 `FULL`），每个基准一个 `*sql.DB`，每次用自己的新文件，所有驱动都核对过相同的设置。有几项照搬 [cvilsmeier/go-sqlite-bench](https://github.com/cvilsmeier/go-sqlite-bench)，每一项都核对读出来的结果。各驱动轮流跑，每轮每个基准各跑一次，每轮换下一个驱动先跑，这样机器上的其他负载对大家的影响一样。每格是各轮的中位数，`±` 是它的 95% 置信区间。每行最好的那个，区间和别的驱动都不重叠时才加粗。表格由 `bench/cmd/benchrun` 从 `bench/published/` 生成，不手写。

| 驱动 | 版本 | 构建方式 |
| --- | --- | --- |
| 本驱动 | 见每节的提交 | C 编译成 Go 汇编，`CGO_ENABLED=0` |
| mattn/go-sqlite3 | v1.14.52 | cgo |
| modernc.org/sqlite | v1.61.1 | C 翻译成 Go |
| ncruces/go-sqlite3 | v0.36.0 | SQLite 先编成 wasm，再由 wasm2go 翻译成 Go |

## linux/amd64

一台 Google Cloud 虚拟机（t2d-standard-4），AMD EPYC 7B13，4 个核，每核一个线程。它上面系统调用很慢（`getppid` 要 415 ns），所以凡是加锁、写文件的操作都比台式机贵。磁盘是虚拟机的持久磁盘：一次带 fsync 的提交约 1.2 到 1.3 ms。

### 单线程

`GOMAXPROCS=1`，绑在一个核上。并发场景的 goroutine 在上面轮流跑。

<!-- bench:linux-amd64-1thread -->
提交 `0d24c63`，Go 1.27.4，AMD EPYC 7B13，Linux 7.0.0-1017-gcp x86_64，GOMAXPROCS 1，共 1 个线程，2026-11-29。取 6 轮的中位数，± 是它的 95% 置信区间。负载（1、5、15 分钟）开始前 0.00 0.01 0.04，结束后 1.10 1.15 0.81。

每次操作的耗时，越低越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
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
| 几何平均 | 321 µs | 622 µs | 711 µs | 556 µs |

速率，越高越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Large/size=50k | 2253 MB/s ±11% | **2453 MB/s** ±3% | 2066 MB/s ±2% | 2137 MB/s ±2% |
| Large/size=200k | 2229 MB/s ±5% | **2462 MB/s** ±3% | 2148 MB/s ±3% | 2151 MB/s ±2% |
| ReadWrite | 6016 writes/s ±19% | 4311 writes/s ±33% | 6782 writes/s ±34% | 5085 writes/s ±12% |

每次操作的内存分配次数，越低越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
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

### 全部 4 个核

机器上没有别的任务。只跑用多个 goroutine 的场景。

<!-- bench:linux-amd64-4threads -->
提交 `0d24c63`，Go 1.27.4，AMD EPYC 7B13，Linux 7.0.0-1017-gcp x86_64，GOMAXPROCS 4，共 4 个线程，2026-11-29。取 6 轮的中位数，± 是它的 95% 置信区间。负载（1、5、15 分钟）开始前 0.13 0.06 0.90，结束后 2.49 2.01 1.55。

每次操作的耗时，越低越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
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
| 几何平均 | 117 µs | 449 µs | 491 µs | 310 µs |

速率，越高越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| ReadWrite | **41029 writes/s** ±3% | 15277 writes/s ±5% | 4609 writes/s ±13% | 26558 writes/s ±2% |

每次操作的内存分配次数，越低越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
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
提交 `0d24c63`，Go 1.27.2，Apple M4，Darwin 24.3.0 arm64，GOMAXPROCS 10，共 10 个线程，2026-11-29。取 10 轮的中位数，± 是它的 95% 置信区间。负载（1、5、15 分钟）开始前 4.05 3.74 3.43，结束后 4.51 3.60 3.37。

每次操作的耗时，越低越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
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
| 几何平均 | 67.4 µs | 130 µs | 263 µs | 152 µs |

速率，越高越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Large/size=50k | 5885 MB/s ±2% | 6051 MB/s ±3% | 5527 MB/s ±3% | 5744 MB/s ±1% |
| Large/size=200k | 5695 MB/s ±2% | 5923 MB/s ±3% | 5353 MB/s ±8% | 5585 MB/s ±2% |
| ReadWrite | **47847 writes/s** ±5% | 16267 writes/s ±1% | 28671 writes/s ±7% | 20189 writes/s ±3% |

每次操作的内存分配次数，越低越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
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

## 很多写者同时写

`bench/contention_test.go` 里的 `TestContention` 让 64 或 256 个 goroutine 同时写，每个驱动每项跑 30 秒，每个驱动的 `busy_timeout` 都是 5 秒，数一数有多少次写报了 `database is locked`。转账是一个事务，先读两行再改它们。事务里做的事，是程序拿着写锁在事务里花的时间，就像程序在两条语句之间算点东西。每一项都检查余额加起来没变。`benchrun contention` 在每个驱动上跑它（见 [bench/README.md](../bench/README.md)）。

<!-- bench:contention-linux-amd64 -->
提交 `0d24c63`，Go 1.27.4，cgo with gcc (Ubuntu 15.2.0-16ubuntu1) 15.2.0，AMD EPYC 7B13，Linux 7.0.0-1017-gcp x86_64，GOMAXPROCS 4，共 4 个线程，2026-11-29。负载（1、5、15 分钟）开始前 2.55 2.14 1.44，结束后 3.00 2.40 1.95。

**最慢的一次写**（一个事务，或一条自动提交的语句），以及每项 30 秒里有多少次写报 `database is locked`：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 13.4 ms | 3.83 s | 2.83 s | 77.6 ms |
| 事务，64 个 goroutine，deferred | 1.89 s，5955730 次锁错误 | 979 ms，3623021 次锁错误 | 56.2 ms，1932841 次锁错误 | 1.65 s，2464977 次锁错误 |
| 事务，64 个 goroutine，`_txlock=immediate` | 27.4 ms | 4.93 s | 4.43 s | 197 ms |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 164 ms | 5.01 s，35 次锁错误 | 5.01 s，19 次锁错误 | 1.52 s |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 163 ms | 4.94 s，56 次锁错误 | 5.01 s，28 次锁错误 | 1.66 s |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 101 ms | 5.01 s，266 次锁错误 | 5.01 s，252 次锁错误 | 3.72 s |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 330 ms | 5.01 s，273 次锁错误 | 5.02 s，244 次锁错误 | 4.85 s |

**每秒完成的写**，所有 goroutine 加起来：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 297k writes/s | 47458 writes/s | 32624 writes/s | 30197 writes/s |
| 事务，64 个 goroutine，deferred | 5298 writes/s | 2424 writes/s | 1656 writes/s | 1531 writes/s |
| 事务，64 个 goroutine，`_txlock=immediate` | 15448 writes/s | 13759 writes/s | 9322 writes/s | 8650 writes/s |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 430 writes/s | 370 writes/s | 359 writes/s | 358 writes/s |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 427 writes/s | 378 writes/s | 362 writes/s | 351 writes/s |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 1681 writes/s | 774 writes/s | 742 writes/s | 1722 writes/s |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 837 writes/s | 699 writes/s | 720 writes/s | 622 writes/s |

**WAL 最大到多大**。WAL 一直涨，说明检查点拷回去的比写进来的少，剩下那部分写入还没付出代价：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 3.95 MiB | 5.51 GiB | 3.79 GiB | 3.51 GiB |
| 事务，64 个 goroutine，deferred | 112 MiB | 460 MiB | 314 MiB | 281 MiB |
| 事务，64 个 goroutine，`_txlock=immediate` | 3.93 MiB | 2.55 GiB | 1.74 GiB | 1.61 GiB |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 3.93 MiB | 47.4 MiB | 69.1 MiB | 69.1 MiB |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 3.94 MiB | 61.3 MiB | 104 MiB | 109 MiB |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 3.93 MiB | 4.37 MiB | 4.71 MiB | 3.99 MiB |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 3.93 MiB | 131 MiB | 139 MiB | 120 MiB |

<!-- /bench:contention-linux-amd64 -->

- **先读后写的 deferred 事务**在每个驱动上大多数都失败。WAL 模式下这种事务不能等写锁：别的写者一提交，它读到的快照就旧了。这种事务用 `_txlock=immediate` 开始。
- **用 `_txlock=immediate`，或者第一条语句就写**，本驱动没有一次写报 `database is locked`，最慢的一次 27 到 330 ms。同一个进程里的写者按到达顺序排队，一次写只等排在它前面的写。别的驱动里写者去抢 SQLite 的锁，两次尝试之间睡得越来越久：大多数写很快就过去了，少数几次一输再输，直到 busy timeout。mattn 和 modernc 在这样的场景里只有一项没有写因此失败，而同时大多数写只等了几毫秒。ncruces 这一轮没有。
- **等待分得均匀**，所以写者排队时本驱动的中位数更长：每个事务里做 2 ms 的事时，中位数 148 ms，mattn 和 modernc 6 到 7 ms，第 99 百分位 163 ms，它们 2.7 秒。
- **每秒完成的写**：事务比 mattn 多 12% 到 20%，`synchronous=FULL` 下是 2.2 倍，自动提交的插入是 6.3 倍，因为组提交把它们合成一次提交。
- **别的驱动的 WAL 涨到了几 GB**，在这台机器上 30 秒内：mattn 自动提交插入时 5.51 GiB，`_txlock=immediate` 时 2.55 GiB，modernc 和 ncruces 1.61 到 3.79 GiB。SQLite 只在没有连接读 WAL 的那一刻把它从头写，而它们的 64 个写者全在 SQLite 里面，要么在事务中，要么在 busy handler 里重试，这一刻等不来。数据不会丢，但负载停了文件也不缩，一直占着磁盘。这样插入 30 秒后崩溃，再打开时第一次读，mattn 的库在 WAL 已进页缓存时要 2.2 秒，不在时 33 秒，modernc 是 1.7 秒和 19 秒，本驱动是 2.3 ms 和 63 ms（`TestReopenAfterCrash`，见 [bench/README.md](../bench/README.md)）。本驱动在写者进 SQLite 之前就让它们排队，每 1000 帧把 WAL 从头写：WAL 一直不到 4 MiB，deferred 事务时到了 112 MiB，因为 64 个叠在一起的读占满了 SQLite 的读者槽，到 64 MiB 上限时从头写可能失败（见 [architecture.zh-CN.md](architecture.zh-CN.md#wal-长度的上限)）。在 10 核的 Apple M4 上 mattn 的 WAL 只到 12 MiB，所以涨到多大取决于机器。

### 在 Windows 上

同一个测试跑在 GitHub 的 Windows runner 上，`windows-2025`（x64）和 `windows-11-arm`（Arm），每种架构所有驱动在同一台 runner 上跑，由 `bench-windows` 工作流运行（见 [bench/README.md](../bench/README.md)）。mattn 的 cgo 在 x64 上用 runner 自带的 MinGW gcc 编译，在 Arm 上用 llvm-mingw，因为 Arm runner 的 gcc 只能编出 x86-64。x64 上数据库放在 runner 的工作盘上：它的系统盘在一个 job 的某几分钟里刷一次盘要等好几秒，这几秒落在当时正在跑的那个驱动头上。这些 runner 是共享的虚拟机，时间在两次运行之间比上面那台 linux 机器波动大。要看的是 `database is locked` 的次数。

<!-- bench:contention-windows-amd64 -->
提交 `781bd18`，Go 1.27.4，cgo with gcc (x86_64-posix-seh-rev1, Built by MinGW-Builds project) 15.2.0，AMD EPYC 9V74 80-Core Processor，Windows 10.0.26100.33828 amd64，GOMAXPROCS 4，共 4 个线程，2026-11-29。

**最慢的一次写**（一个事务，或一条自动提交的语句），以及每项 30 秒里有多少次写报 `database is locked`：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 16.1 ms | 5.34 s，24 次锁错误 | 5.06 s，16 次锁错误 | 181 ms |
| 事务，64 个 goroutine，deferred | 890 ms，4545741 次锁错误 | 1.72 s，2550485 次锁错误 | 64.6 ms，1237274 次锁错误 | 1.39 s，2539199 次锁错误 |
| 事务，64 个 goroutine，`_txlock=immediate` | 30.8 ms | 5.49 s，138 次锁错误 | 5.02 s，97 次锁错误 | 1.86 s |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 176 ms | 5.51 s，303 次锁错误 | 5.02 s，329 次锁错误 | 4.87 s，22 次锁错误 |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 175 ms | 5.58 s，262 次锁错误 | 5.02 s，300 次锁错误 | 4.86 s，8 次锁错误 |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 126 ms | 5.50 s，219 次锁错误 | 5.02 s，192 次锁错误 | 1.27 s |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 412 ms | 5.57 s，1277 次锁错误 | 5.02 s，1229 次锁错误 | 4.95 s，10 次锁错误 |

**每秒完成的写**，所有 goroutine 加起来：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 269k writes/s | 52883 writes/s | 46469 writes/s | 33991 writes/s |
| 事务，64 个 goroutine，deferred | 1166 writes/s | 5304 writes/s | 3476 writes/s | 1309 writes/s |
| 事务，64 个 goroutine，`_txlock=immediate` | 11827 writes/s | 17838 writes/s | 15404 writes/s | 14230 writes/s |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 403 writes/s | 401 writes/s | 416 writes/s | 411 writes/s |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 400 writes/s | 398 writes/s | 420 writes/s | 409 writes/s |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 3978 writes/s | 4129 writes/s | 4033 writes/s | 3747 writes/s |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 659 writes/s | 650 writes/s | 747 writes/s | 754 writes/s |

**WAL 最大到多大**。WAL 一直涨，说明检查点拷回去的比写进来的少，剩下那部分写入还没付出代价：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 3.96 MiB | 16.3 MiB | 12.7 MiB | 13.3 MiB |
| 事务，64 个 goroutine，deferred | 224 MiB | 736 MiB | 655 MiB | 194 MiB |
| 事务，64 个 goroutine，`_txlock=immediate` | 3.93 MiB | 6.44 MiB | 6.30 MiB | 5.64 MiB |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 3.93 MiB | 3.96 MiB | 3.96 MiB | 3.96 MiB |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 3.94 MiB | 3.99 MiB | 4.00 MiB | 4.03 MiB |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 3.93 MiB | 3.95 MiB | 3.95 MiB | 3.96 MiB |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 3.93 MiB | 3.96 MiB | 4.00 MiB | 5.06 MiB |

<!-- /bench:contention-windows-amd64 -->

<!-- bench:contention-windows-arm64 -->
提交 `781bd18`，Go 1.27.4，cgo with clang version 23.1.5 (https://github.com/llvm/llvm-project.git 392dfff97d29b59d77e5cac6d4b6ef2585fe7117)，Cobalt 100，Windows 10.0.26200.9974 arm64，GOMAXPROCS 4，共 4 个线程，2026-11-29。

**最慢的一次写**（一个事务，或一条自动提交的语句），以及每项 30 秒里有多少次写报 `database is locked`：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 546 ms | 5.52 s，10 次锁错误 | 5.05 s，58 次锁错误 | 478 ms |
| 事务，64 个 goroutine，deferred | 2.72 s，2996234 次锁错误 | 1.58 s，2153363 次锁错误 | 55.2 ms，326381 次锁错误 | 1.60 s，2827965 次锁错误 |
| 事务，64 个 goroutine，`_txlock=immediate` | 179 ms | 5.53 s，139 次锁错误 | 5.07 s，69 次锁错误 | 905 ms |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 538 ms | 5.60 s，221 次锁错误 | 5.04 s，62 次锁错误 | 2.64 s |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 314 ms | 5.99 s，241 次锁错误 | 5.04 s，53 次锁错误 | 2.69 s |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 420 ms | 5.52 s，298 次锁错误 | 5.04 s，164 次锁错误 | 4.01 s |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 673 ms | 5.63 s，1126 次锁错误 | 6.03 s，732 次锁错误 | 5.00 s，18 次锁错误 |

**每秒完成的写**，所有 goroutine 加起来：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 156k writes/s | 22837 writes/s | 10446 writes/s | 8893 writes/s |
| 事务，64 个 goroutine，deferred | 999 writes/s | 3904 writes/s | 687 writes/s | 915 writes/s |
| 事务，64 个 goroutine，`_txlock=immediate` | 4649 writes/s | 6922 writes/s | 2469 writes/s | 2038 writes/s |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 378 writes/s | 379 writes/s | 370 writes/s | 367 writes/s |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 365 writes/s | 363 writes/s | 362 writes/s | 365 writes/s |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 225 writes/s | 245 writes/s | 189 writes/s | 157 writes/s |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 546 writes/s | 599 writes/s | 440 writes/s | 404 writes/s |

**WAL 最大到多大**。WAL 一直涨，说明检查点拷回去的比写进来的少，剩下那部分写入还没付出代价：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 3.95 MiB | 286 MiB | 1.21 GiB | 1.03 GiB |
| 事务，64 个 goroutine，deferred | 192 MiB | 707 MiB | 123 MiB | 166 MiB |
| 事务，64 个 goroutine，`_txlock=immediate` | 3.93 MiB | 9.36 MiB | 479 MiB | 396 MiB |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 3.93 MiB | 4.55 MiB | 67.5 MiB | 71.0 MiB |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 3.94 MiB | 4.66 MiB | 112 MiB | 114 MiB |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 3.93 MiB | 3.94 MiB | 8.31 MiB | 29.8 MiB |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 3.93 MiB | 4.00 MiB | 84.6 MiB | 78.0 MiB |

<!-- /bench:contention-windows-arm64 -->

- **用 `_txlock=immediate`，或者第一条语句就写**，本驱动在 x64 和 Arm 上都没有一次写报 `database is locked`，最慢的一次 30.8 到 673 ms。mattn 和 modernc 在每一项这样的场景里都有写因此失败，ncruces 在 256 个 goroutine 时有（x64 上 10 次，Arm 上 18 次），x64 上每个事务里做 2 ms 的事时也有（22 次和 8 次）。
- **短事务在 Windows 上比 mattn 慢。**用 `_txlock=immediate` 且事务里不做事时，本驱动在 x64 上每秒 11827 次，Arm 上 4649 次，mattn 是 17838 和 6922 次，而在 linux 上本驱动比 mattn 多（15448 对 13759）。本驱动的写者按顺序轮流拿锁，所以几乎每个事务都在一个没做上一次提交的连接上跑，SQLite 会丢掉这个连接的页缓存，把页重新读一遍，这在 Windows 上比 linux 上贵。用 mattn 时，刚提交的连接接着写，别的连接在 SQLite 的 busy handler 里睡着，所以它的缓存一直是热的，它在 x64 上有 138 次写、Arm 上有 139 次写报了 `database is locked`。事务里做 1 或 2 ms 的事时几个驱动持平：x64 上本驱动每秒 400 到 659 次写，mattn 398 到 650 次，Arm 上 365 到 546 次对 363 到 599 次。
- **自动提交的插入**由组提交合并，仍然最多：x64 上每秒 269k 次，Arm 上 156k 次，mattn 是 52883 和 22837 次。
- **别的驱动的 WAL** 在插入用例里，Arm 上到了 286 MiB 到 1.21 GiB，x64 上盘快，是 13 到 16 MiB，本驱动 4 MiB。用 deferred 事务时，本驱动的 WAL 在 x64 上到了 224 MiB，在 Arm 上到了 192 MiB，比 mattn（736 和 707 MiB）小，比 ncruces（194 和 166 MiB）大，在 Arm 上也比 modernc（123 MiB）大（见 [wal-growth.zh-CN.md](wal-growth.zh-CN.md)）。

## 复制

[复制](replication.zh-CN.md)在程序里复制每次提交，所以 CPU 花在程序自己的进程里。`replica` 里的 `BenchmarkGroupCommit` 让 8 个或 64 个 goroutine 同时插入，每次一行（WAL，`synchronous=NORMAL`），分别关掉和打开复制。存储是同一台机器另一个核上的 MinIO，它的开销不落在基准的核上，就像存储在别的机器上时一样。

提交 `8671819`，Go 1.27.4，AMD EPYC 7B13（4 核，没有超线程），Linux 7.0.0-1017-gcp，2026-11-20。每组跑 6 轮，用 benchstat 比较（`~` 表示和噪声分不开）。负载开始前 0.00，结束后 2.42。原始输出在 [bench/published/replica/](../bench/published/replica/)。

单核（`GOMAXPROCS=1`，在核 0 上，MinIO 在核 3）：

```
              关复制          开复制
g=8           24.27µ ± 3%    24.13µ ± 3%        ~ (p=0.818 n=6)
g=64          22.28µ ± 2%    23.08µ ± 1%   +3.57% (p=0.002 n=6)
geomean       23.25µ         23.60µ        +1.48%
```

三核（`GOMAXPROCS=3`，在核 0 到 2 上，MinIO 在核 3）：

```
              关复制          开复制
g=8           12.20µ ±  2%   12.33µ ±  2%        ~ (p=0.180 n=6)
g=64           4.154µ ± 4%    4.098µ ± 10%       ~ (p=0.937 n=6)
geomean        7.118µ         7.107µ        -0.15%
```

也就是说，开复制后每次插入最多多花约 4%，三核上看不出差别。用 MinIO 二进制自己跑一遍，把它绑在基准以外的核上（linux 上 `MINIO` 可以指向一个执行 `taskset -c 3 minio "$@"` 的脚本，测试本身用 `taskset -c 0` 跑）：

```sh
MINIO=<minio> go test ./replica -run '^$' -bench GroupCommit -benchtime 3s -count 6
```

## 和 C 版 SQLite 比

同一份 SQLite 3.54.1，用 `engine/sqlite.c` 里的编译选项，由 clang `-O2` 编成直接调用 C API 的 C 程序。负载和四列各是什么见 [bench/README.md](../bench/README.md#against-sqlite-in-c)。简单说：SQLite(C) 和 liustack/sqlite(直接调用) 把每条语句编译一次，反复执行，直接调 C API 或驱动本身。两列 (database/sql) 像普通程序一样读写：每个读者一个 `*sql.Conn`，用 `QueryRowContext`，每次写用 `db.Exec`。mattn 通过 cgo 跑 SQLite 的 C。

### linux/amd64

<!-- bench:native-linux-amd64 -->
提交 `0d24c63`，Go 1.27.4，Ubuntu clang version 22.1.8 (++20260714015917+ca7933e47d3a-1~exp1~20260714135927.17)，AMD EPYC 7B13，Linux 7.0.0-1017-gcp x86_64，GOMAXPROCS 4，共 4 个线程，2026-11-29。取 10 轮的中位数，± 是它的 95% 置信区间。负载（1、5、15 分钟）开始前 0.12 1.09 1.27，结束后 5.82 4.20 3.62。

**引擎计算速度**：每项工作在一条连接、`:memory:` 上花的时间，越短越好。最后一列是 liustack/sqlite 比 C 多花的时间：

| 基准 | SQLite(C) | liustack/sqlite | 比 C 慢 |
| :-- | --: | --: | --: |
| 一条语句插入 100 万行 | **472 ms** ±4% | 520 ms ±1% | +10% |
| 给 100 万个文本建索引 | **394 ms** ±0% | 398 ms ±1% | +1% |
| 排序 100 万个文本 | **3.98 s** ±2% | 4.51 s ±1% | +13% |
| 100 万行分 1000 组求平均 | **312 ms** ±1% | 378 ms ±3% | +21% |
| 30 万行按主键连 100 万行的表 | **76.2 ms** ±2% | 88.4 ms ±2% | +16% |
| 递归 CTE 走 200 万步 | **442 ms** ±1% | 483 ms ±0% | +9% |
| 100 万个文本做 LIKE 和字符串函数 | **85.2 ms** ±3% | 90.3 ms ±0% | +6% |
| 生成并读取 30 万个 JSON 对象 | **413 ms** ±1% | 489 ms ±1% | +19% |
| 100 万个数算 sqrt、sin、log、pow | **162 ms** ±3% | 196 ms ±1% | +21% |
| 20 万篇文档里做 4 次 FTS5 搜索 | **2.94 ms** ±1% | 3.41 ms ±0% | +16% |
| 几何平均 | 205 ms | 232 ms | +13% |

**吞吐量**：所有线程加起来每秒完成多少次读或写，文件是 WAL 模式、10 万行，越高越好：

| 基准 | SQLite(C) | liustack/sqlite(直接调用) | liustack/sqlite(database/sql) | mattn(database/sql) |
| :-- | --: | --: | --: | --: |
| 1 个线程，每次按主键读一行 | 194k reads/s ±1% | **376k reads/s** ±2% | 292k reads/s ±3% | 103k reads/s ±2% |
| 8 个线程，每次按主键读一行 | 1198k reads/s ±11% | **1351k reads/s** ±3% | 1039k reads/s ±4% | 450k reads/s ±4% |
| 64 个线程，每次按主键读一行 | 1158k reads/s ±5% | **1357k reads/s** ±4% | 990k reads/s ±5% | 462k reads/s ±5% |
| 1 个线程，每次按主键读一行，整个文件在缓存里 | 244k reads/s ±1% | **733k reads/s** ±4% | 488k reads/s ±3% | 116k reads/s ±1% |
| 8 个线程，每次按主键读一行，整个文件在缓存里 | 1662k reads/s ±13% | **2404k reads/s** ±4% | 1602k reads/s ±4% | 499k reads/s ±5% |
| 64 个线程，每次按主键读一行，整个文件在缓存里 | 1375k reads/s ±9% | **2225k reads/s** ±6% | 1405k reads/s ±5% | 364k reads/s ±5% |
| 8 个线程照上面读，同时另有 8 个线程在写 | 1191k reads/s ±5% | 1104k reads/s ±6% | 689k reads/s ±4% | 171k reads/s ±3% |
| 8 个线程，每次插入一行，同时另有 8 个线程在读 | 2006 writes/s ±33% | 17122 writes/s ±20% | **25689 writes/s** ±15% | 15926 writes/s ±3% |
| 64 个线程，每次插入一行，`synchronous=FULL` | 857 writes/s ±3% | 58543 writes/s ±4% | 57966 writes/s ±4% | 868 writes/s ±2% |

<!-- /bench:native-linux-amd64 -->

### darwin/arm64

<!-- bench:native-darwin-arm64 -->
提交 `0d24c63`，Go 1.27.2，Homebrew clang version 22.1.8，Apple M4，Darwin 24.3.0 arm64，GOMAXPROCS 10，共 10 个线程，2026-11-29。取 10 轮的中位数，± 是它的 95% 置信区间。负载（1、5、15 分钟）开始前 2.58 3.21 3.24，结束后 7.94 8.38 7.25。

**引擎计算速度**：每项工作在一条连接、`:memory:` 上花的时间，越短越好。最后一列是 liustack/sqlite 比 C 多花的时间：

| 基准 | SQLite(C) | liustack/sqlite | 比 C 慢 |
| :-- | --: | --: | --: |
| 一条语句插入 100 万行 | **191 ms** ±2% | 241 ms ±3% | +26% |
| 给 100 万个文本建索引 | 210 ms ±2% | 214 ms ±3% | +2% |
| 排序 100 万个文本 | **1.57 s** ±3% | 1.75 s ±3% | +12% |
| 100 万行分 1000 组求平均 | **153 ms** ±4% | 199 ms ±7% | +30% |
| 30 万行按主键连 100 万行的表 | **36.1 ms** ±1% | 46.3 ms ±1% | +28% |
| 递归 CTE 走 200 万步 | **200 ms** ±1% | 244 ms ±1% | +22% |
| 100 万个文本做 LIKE 和字符串函数 | **46.5 ms** ±1% | 47.8 ms ±7% | +3% |
| 生成并读取 30 万个 JSON 对象 | **211 ms** ±1% | 231 ms ±1% | +9% |
| 100 万个数算 sqrt、sin、log、pow | **67.5 ms** ±1% | 89.8 ms ±1% | +33% |
| 20 万篇文档里做 4 次 FTS5 搜索 | **1.26 ms** ±2% | 1.81 ms ±1% | +43% |
| 几何平均 | 94.7 ms | 114 ms | +20% |

**吞吐量**：所有线程加起来每秒完成多少次读或写，文件是 WAL 模式、10 万行，越高越好：

| 基准 | SQLite(C) | liustack/sqlite(直接调用) | liustack/sqlite(database/sql) | mattn(database/sql) |
| :-- | --: | --: | --: | --: |
| 1 个线程，每次按主键读一行 | 671k reads/s ±4% | **1062k reads/s** ±4% | 818k reads/s ±3% | 326k reads/s ±3% |
| 8 个线程，每次按主键读一行 | 919k reads/s ±2% | **1689k reads/s** ±3% | 1492k reads/s ±2% | 779k reads/s ±4% |
| 64 个线程，每次按主键读一行 | 811k reads/s ±5% | **1601k reads/s** ±3% | 1349k reads/s ±2% | 684k reads/s ±3% |
| 1 个线程，每次按主键读一行，整个文件在缓存里 | 882k reads/s ±4% | **2032k reads/s** ±1% | 1442k reads/s ±2% | 396k reads/s ±2% |
| 8 个线程，每次按主键读一行，整个文件在缓存里 | 1405k reads/s ±2% | **3889k reads/s** ±1% | 3125k reads/s ±1% | 873k reads/s ±3% |
| 64 个线程，每次按主键读一行，整个文件在缓存里 | 1201k reads/s ±7% | **3182k reads/s** ±7% | 2579k reads/s ±5% | 759k reads/s ±2% |
| 8 个线程照上面读，同时另有 8 个线程在写 | 585k reads/s ±10% | 601k reads/s ±3% | 565k reads/s ±3% | 317k reads/s ±4% |
| 8 个线程，每次插入一行，同时另有 8 个线程在读 | 17922 writes/s ±3% | **80057 writes/s** ±2% | 70411 writes/s ±3% | 18031 writes/s ±2% |
| 64 个线程，每次插入一行，`synchronous=FULL` | 21710 writes/s ±45% | 560k writes/s ±3% | 535k writes/s ±3% | 42659 writes/s ±10% |

<!-- /bench:native-darwin-arm64 -->

从表里能看出：

- **引擎内部的计算**在 linux 上最多比 C 多花 21% 的时间，在 darwin 上最多 43%，几何平均分别是 13% 和 20%，建索引和 `LIKE` 与 C 相差不超过 6%：C 编成的 Go 汇编接近 clang 为本机生成的代码，但不如它。引擎用的还是 musl 的字符串和数学函数，数学函数编译时不开 fused multiply-add，这样每个平台算出的每一位都相同，而 C 程序用的是系统自带的。
- **单个读者**比 C 快：liustack/sqlite(直接调用) 每秒读的行数是 C 的 1.6 到 3.0 倍。C 里每次读都要用一次 `fcntl` 拿 WAL 的读锁，再用一次还回去，除非进程里另一个连接正拿着。liustack/sqlite 在最后一个读者离开后把锁多留约一毫秒，下一次读就不用系统调用（见 `internal/vfs`）。linux 虚拟机上系统调用最贵。
- **多个读者**在 linux 上读的行数比 C 多：liustack/sqlite(直接调用) 是 C 的 1.1 到 1.6 倍。这时 C 的读者之间共用读锁，也不用系统调用，所以单个读者时的优势少了一部分。darwin 上领先得更多，是 C 的 1.8 到 2.8 倍：那里 C 的读者约一半时间在等进程里管 WAL 锁的那把 pthread 互斥锁，几个线程一抢，macOS 就让它们进内核睡眠。liustack/sqlite 的读者只用一步原子操作加入进程已经拿着的锁，不等任何互斥锁。
- **通过 `database/sql`** 读比 liustack/sqlite(直接调用) 多花 13% 到 58% 的时间，差的是 `database/sql` 自己的开销，linux 上 8 个以上读者时这让 liustack/sqlite 是 C 的 85% 到 102%。mattn 也要付这份开销，外加一次 cgo 调用。连接会留着读查询的语句，所以每次查询不用重新编译（见 [docs/architecture.zh-CN.md](architecture.zh-CN.md#查询的语句留着复用)）。用 `*sql.Stmt` 的话每次查询都要拿 `*sql.DB` 的锁，在 `*sql.Conn` 上准备的也一样，所以基准里不用它。
- **读者旁边有写者**时，直接调用 liustack/sqlite 读出的行数和 C 差不多（linux 上是 C 的 93%，两边的区间有重叠，darwin 上 103%），通过 `database/sql` 在 linux 上是 58%，darwin 上 97%。旁边的写者插入的行数在 linux 上是 C 的 8.5 到 13 倍，darwin 上 3.9 到 4.5 倍。写者提交得越多，读者读得越少，换哪个驱动都一样：读者看到新的提交，就把手上的页丢掉重新读（见 [busy-cores.zh-CN.md](busy-cores.zh-CN.md#6-怎么量)）。mattn 同样通过 `database/sql`，在 linux 上插入的行数约是本驱动的五分之三，读的行数约四分之一。
- **写**是组提交起作用的地方：一次提交带上很多次插入，所以 64 个写者加 `synchronous=FULL` 时（C 的每个写者都要等自己的 fsync），liustack/sqlite 插入的行数是 C 的 25 到 68 倍。有读者在旁边时是 C 的 3.9 到 13 倍。

## 数字说明了什么

- **读**比 cgo 快：按主键读一行用一半左右的时间（linux 上 3.83 µs，别的驱动 7.23 到 9.39 µs），读 10 万行 36 ms，别的 55 到 83 ms，查一个用户和他的 400 条评论 518 µs，别的 826 µs 到 1.13 ms。调用引擎就是普通的 Go 调用，不用跨 cgo，而且同进程里另一个读正在进行或刚结束时，读事务不在内核里加锁（见 `internal/vfs`）。
- **多个写者**是组提交显出效果的地方：从 8 个写者起，一次提交带上许多条插入。64 个写者时每条插入 3.36 µs，别的驱动 23 到 31 µs（4 线程）。`synchronous=FULL` 下提交越贵差距越大：64 个写者时每条插入 28.5 µs，别的驱动 1.38 到 24.9 ms。在 Mac 上，modernc 在 64 个写者时把时间花在 SQLite 的忙等处理里，写者等得越久，它每次睡得越长。
- **写者旁边的读者**（ReadWrite，4 线程）：本驱动给读者的服务最快（每次读 2.60 µs，别的 4.03 到 7.10 µs），写者也写得最多（每秒 4.10 万次，ncruces 2.66 万次，mattn 1.53 万次）。
- **单个写者**（Insert）两台机器上都和 mattn 接近。时间花在写 WAL 和 SQLite 协议要求的加锁上，每个驱动的系统调用都一样。
- **连表加分组**（Aggregate）全是引擎内部的计算，在 linux 上和 cgo 用时一样，在 darwin 上多用 11%：引擎是同一份 C，由 LLVM 编译，变成的 Go 汇编接近 clang 为本机生成的代码，但还不如它。
- **大文本**在 linux 上比 mattn 慢 10%（100 行 200 KB 的文本 8.97 ms，mattn 8.13 ms），比 modernc 和 ncruces 快。darwin 上四个驱动持平。
- **内存分配**：数字直接拷进 `Scan` 的目标（`driver.RowsColumnScanner`，Go 1.27），不装进接口，所以扫描的分配次数是 mattn 和 modernc 的一半。
- **和 C 版 SQLite 比**，引擎内部的计算几何平均多花 13%（linux）和 20%（darwin）的时间。单个读者比 C 快，因为读不用为锁做系统调用。linux 上多个读者直接调用 liustack/sqlite 时读的行数比 C 多，通过 `database/sql` 是 C 的 85% 到 102%。64 个写者靠组提交插入的行数是 C 的 25 到 68 倍。linux 上读者旁边有写者时，直接调用读的行数是 C 的 93%，通过 `database/sql` 是 58%，写者插入的行数是 C 的 8.5 到 13 倍。
- **linux 上的 Point** 每次查询都含一次 `fstat`，每个驱动都一样：WAL 为空时（夹具刚拷出来就是这样），SQLite 在每次读开始时读一次数据库文件的大小。这台虚拟机上一次系统调用约 0.8 µs，这一行 linux 和 darwin 的差距大半来自这里。

## 自己再跑一遍

在安静的机器上 `make bench`，用 `benchrun publish` 生成 `bench/published/` 里的一组数据，再 `make bench-docs` 写出表格。步骤和选项见 [bench/README.md](../bench/README.md)。在共用机器上，单线程的测试绑到一个核上跑（`taskset`、`GOMAXPROCS=1`），并发的测试只在没有别的任务时跑。
