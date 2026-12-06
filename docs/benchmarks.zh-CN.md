<!-- translatedFrom: 249ad6acf39c -->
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
提交 `a3d6bc1`，Go 1.27.4，AMD EPYC 7B13，Linux 7.0.0-1017-gcp x86_64，GOMAXPROCS 1，共 1 个线程，2026-12-02。取 6 轮的中位数，± 是它的 95% 置信区间。负载（1、5、15 分钟）开始前 0.00 0.00 0.00，结束后 1.12 1.16 0.77。

每次操作的耗时，越低越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert | **22.9 µs** ±1% | 23.8 µs ±3% | 27.6 µs ±5% | 25.0 µs ±2% |
| InsertTx | **1.49 ms** ±1% | 1.70 ms ±2% | 2.27 ms ±1% | 1.91 ms ±1% |
| Point | **3.87 µs** ±1% | 7.53 µs ±1% | 9.58 µs ±2% | 7.29 µs ±1% |
| Scan | **37.3 ms** ±0% | 82.8 ms ±3% | 76.0 ms ±2% | 54.8 ms ±1% |
| Aggregate | 2.87 ms ±1% | 2.90 ms ±1% | 4.95 ms ±2% | 4.91 ms ±2% |
| PointParallel | **3.84 µs** ±2% | 7.43 µs ±1% | 9.53 µs ±2% | 7.27 µs ±1% |
| InsertParallel/g=1 | **22.7 µs** ±1% | 24.3 µs ±3% | 27.3 µs ±3% | 24.7 µs ±5% |
| InsertParallel/g=8 | 23.2 µs ±8% | 20.1 µs ±13% | 26.6 µs ±9% | 24.9 µs ±2% |
| InsertParallel/g=64 | 20.8 µs ±4% | 22.2 µs ±5% | 31.0 µs ±3% | 30.3 µs ±4% |
| InsertParallelFull/g=1 | 1.33 ms ±6% | 1.38 ms ±8% | 1.38 ms ±10% | 1.35 ms ±5% |
| InsertParallelFull/g=8 | **343 µs** ±6% | 3.28 ms ±21% | 3.42 ms ±26% | 1.34 ms ±5% |
| InsertParallelFull/g=64 | **32.3 µs** ±12% | 5.37 ms ±12% | 9.23 ms ±124% | 1.50 ms ±11% |
| Real/insert | **1.61 ms** ±3% | 1.83 ms ±1% | 2.33 ms ±1% | 2.15 ms ±2% |
| Real/query | **493 µs** ±3% | 908 µs ±2% | 1.13 ms ±1% | 833 µs ±1% |
| Many/n=10 | **9.10 µs** ±1% | 17.3 µs ±3% | 18.1 µs ±1% | 14.3 µs ±1% |
| Many/n=100 | **60.5 µs** ±1% | 114 µs ±4% | 105 µs ±1% | 81.1 µs ±0% |
| Many/n=1000 | **604 µs** ±1% | 1.09 ms ±2% | 984 µs ±1% | 767 µs ±0% |
| Large/size=50k | 2.25 ms ±15% | 2.11 ms ±52% | 2.48 ms ±2% | 2.42 ms ±2% |
| Large/size=200k | 9.23 ms ±2% | **8.42 ms** ±4% | 9.59 ms ±2% | 9.52 ms ±3% |
| Readers/g=2 | **37.5 ms** ±1% | 86.6 ms ±1% | 77.5 ms ±2% | 55.4 ms ±1% |
| Readers/g=4 | **37.5 ms** ±1% | 86.9 ms ±1% | 77.5 ms ±1% | 55.6 ms ±0% |
| Readers/g=8 | **37.7 ms** ±1% | 87.4 ms ±3% | 78.6 ms ±1% | 56.3 ms ±1% |
| ReadWrite | **2.85 µs** ±6% | 4.42 µs ±6% | 6.54 µs ±14% | 8.49 µs ±5% |
| 几何平均 | 328 µs | 632 µs | 732 µs | 564 µs |

速率，越高越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Large/size=50k | 2222 MB/s ±13% | 2371 MB/s ±34% | 2019 MB/s ±2% | 2067 MB/s ±2% |
| Large/size=200k | 2166 MB/s ±2% | **2376 MB/s** ±4% | 2086 MB/s ±2% | 2101 MB/s ±3% |
| ReadWrite | 5867 writes/s ±48% | 4206 writes/s ±30% | 6463 writes/s ±38% | 4879 writes/s ±21% |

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
| InsertParallelFull/g=64 | **11** | 22 | 46 | 112 |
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

### 全部 4 个核

机器上没有别的任务。只跑用多个 goroutine 的场景。

<!-- bench:linux-amd64-4threads -->
提交 `a3d6bc1`，Go 1.27.4，AMD EPYC 7B13，Linux 7.0.0-1017-gcp x86_64，GOMAXPROCS 4，共 4 个线程，2026-12-02。取 6 轮的中位数，± 是它的 95% 置信区间。负载（1、5、15 分钟）开始前 1.37 1.21 0.80，结束后 2.46 2.14 1.43。

每次操作的耗时，越低越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| PointParallel | **1.49 µs** ±6% | 2.82 µs ±11% | 3.87 µs ±5% | 2.89 µs ±13% |
| InsertParallel/g=1 | 23.0 µs ±1% | 22.7 µs ±2% | 25.8 µs ±2% | 23.9 µs ±1% |
| InsertParallel/g=8 | **10.9 µs** ±3% | 22.3 µs ±9% | 26.3 µs ±5% | 24.1 µs ±1% |
| InsertParallel/g=64 | **3.61 µs** ±3% | 22.3 µs ±6% | 30.4 µs ±5% | 29.0 µs ±2% |
| InsertParallelFull/g=1 | 1.34 ms ±14% | 1.34 ms ±5% | 1.35 ms ±6% | 1.38 ms ±18% |
| InsertParallelFull/g=8 | **350 µs** ±10% | 2.06 ms ±18% | 1.95 ms ±19% | 1.37 ms ±6% |
| InsertParallelFull/g=64 | **31.4 µs** ±15% | 28.5 ms ±25% | 28.0 ms ±38% | 1.48 ms ±14% |
| Readers/g=2 | **17.8 ms** ±3% | 41.1 ms ±2% | 38.7 ms ±3% | 28.3 ms ±4% |
| Readers/g=4 | **10.1 ms** ±6% | 22.1 ms ±5% | 22.4 ms ±11% | 15.6 ms ±10% |
| Readers/g=8 | **9.90 ms** ±2% | 22.1 ms ±1% | 20.7 ms ±3% | 15.1 ms ±2% |
| ReadWrite | **2.49 µs** ±4% | 4.19 µs ±21% | 7.58 µs ±12% | 4.47 µs ±7% |
| 几何平均 | 122 µs | 463 µs | 523 µs | 323 µs |

速率，越高越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| ReadWrite | **40168 writes/s** ±5% | 14796 writes/s ±8% | 4377 writes/s ±11% | 25820 writes/s ±4% |

每次操作的内存分配次数，越低越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| PointParallel | **14** | 18 | 30 | 19 |
| InsertParallel/g=1 | **5** | **5** | 6 | **5** |
| InsertParallel/g=8 | 10 | **6** | 7 | **6** |
| InsertParallel/g=64 | 11 | **6** | 7 | 8 |
| InsertParallelFull/g=1 | **5** | **5** | 6 | **5** |
| InsertParallelFull/g=8 | 10 | **6** | 7 | 16 |
| InsertParallelFull/g=64 | **11** | 44 | 54 | 103 |
| Readers/g=2 | **400k** | 800k | 800k | **400k** |
| Readers/g=4 | **400k** | 800k | 800k | **400k** |
| Readers/g=8 | **400k** | 800k | 800k | **400k** |
| ReadWrite | **15** | 19 | 31 | 19 |

<!-- /bench:linux-amd64-4threads -->

## darwin/arm64

<!-- bench:darwin-arm64 -->
提交 `c5ba516`，Go 1.27.2，Apple M4，Darwin 24.3.0 arm64，GOMAXPROCS 10，共 10 个线程，2026-12-06。取 10 轮的中位数，± 是它的 95% 置信区间。负载（1、5、15 分钟）开始前 2.34 1.59 2.03，结束后 2.94 2.96 2.84。

每次操作的耗时，越低越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Insert | 6.05 µs ±1% | 5.97 µs ±1% | 7.30 µs ±2% | 6.95 µs ±2% |
| InsertTx | **472 µs** ±5% | 544 µs ±1% | 737 µs ±1% | 564 µs ±4% |
| Point | **1.11 µs** ±2% | 1.92 µs ±1% | 2.77 µs ±2% | 2.03 µs ±1% |
| Scan | **13.7 ms** ±0% | 29.5 ms ±1% | 29.8 ms ±1% | 20.3 ms ±0% |
| Aggregate | 1.26 ms ±1% | **1.12 ms** ±1% | 2.61 ms ±4% | 1.84 ms ±1% |
| PointParallel | **1.14 µs** ±1% | 1.50 µs ±1% | 1.72 µs ±2% | 2.31 µs ±3% |
| InsertParallel/g=1 | 6.21 µs ±2% | 5.98 µs ±3% | 7.32 µs ±1% | 6.96 µs ±3% |
| InsertParallel/g=8 | **3.07 µs** ±2% | 6.81 µs ±5% | 8.11 µs ±7% | 38.4 µs ±6% |
| InsertParallel/g=64 | **1.17 µs** ±2% | 10.3 µs ±12% | 10.6 ms ±75% | 80.2 µs ±9% |
| InsertParallelFull/g=1 | 45.8 µs ±62% | 32.3 µs ±115% | 50.4 µs ±43% | 34.4 µs ±160% |
| InsertParallelFull/g=8 | **9.33 µs** ±123% | 34.0 µs ±134% | 65.7 µs ±53% | 47.4 µs ±8% |
| InsertParallelFull/g=64 | **1.65 µs** ±2% | 129 µs ±38% | 29.4 ms ±12% | 84.4 µs ±2% |
| DirectPoint | **1.03 µs** ±1% | 3.68 µs ±2% | 5.27 µs ±2% | 4.22 µs ±2% |
| DirectReadTx | **3.70 µs** ±1% | 12.9 µs ±1% | 17.5 µs ±1% | 14.9 µs ±3% |
| DirectInsert | **6.06 µs** ±1% | 7.17 µs ±1% | 8.98 µs ±2% | 8.47 µs ±2% |
| Real/insert | 562 µs ±1% | 566 µs ±2% | 997 µs ±2% | 721 µs ±1% |
| Real/query | **202 µs** ±1% | 366 µs ±1% | 555 µs ±0% | 339 µs ±1% |
| Many/n=10 | **2.71 µs** ±1% | 4.87 µs ±1% | 5.28 µs ±1% | 4.42 µs ±1% |
| Many/n=100 | **19.2 µs** ±1% | 34.0 µs ±2% | 33.0 µs ±0% | 26.7 µs ±2% |
| Many/n=1000 | **189 µs** ±1% | 337 µs ±2% | 322 µs ±1% | 253 µs ±1% |
| Large/size=50k | 862 µs ±1% | **818 µs** ±1% | 916 µs ±1% | 877 µs ±1% |
| Large/size=200k | 3.50 ms ±3% | **3.34 ms** ±2% | 3.71 ms ±2% | 3.55 ms ±3% |
| Readers/g=2 | **7.34 ms** ±2% | 15.6 ms ±1% | 15.8 ms ±1% | 10.9 ms ±0% |
| Readers/g=4 | **4.69 ms** ±3% | 9.35 ms ±2% | 9.58 ms ±1% | 6.79 ms ±2% |
| Readers/g=8 | **4.37 ms** ±3% | 8.26 ms ±3% | 8.22 ms ±1% | 5.92 ms ±3% |
| ReadWrite | **1.58 µs** ±3% | 2.52 µs ±2% | 2.33 µs ±1% | 5.04 µs ±4% |
| Like | 4.57 ms ±1% | **4.45 ms** ±2% | 11.4 ms ±1% | 9.40 ms ±1% |
| NameIndex | **1.86 µs** ±1% | 2.51 µs ±2% | 3.34 µs ±2% | 2.84 µs ±4% |
| 几何平均 | 48.5 µs | 90.8 µs | 179 µs | 110 µs |

速率，越高越好：

| 基准 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| Large/size=50k | 5801 MB/s ±1% | **6112 MB/s** ±1% | 5459 MB/s ±1% | 5699 MB/s ±1% |
| Large/size=200k | 5722 MB/s ±3% | **5980 MB/s** ±2% | 5386 MB/s ±2% | 5640 MB/s ±3% |
| ReadWrite | **46762 writes/s** ±3% | 19272 writes/s ±2% | 29412 writes/s ±2% | 20346 writes/s ±4% |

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
| InsertParallel/g=64 | 11 | **6** | 47 | 8 |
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
提交 `a3d6bc1`，Go 1.27.4，cgo with gcc (Ubuntu 15.2.0-16ubuntu1) 15.2.0，AMD EPYC 7B13，Linux 7.0.0-1017-gcp x86_64，GOMAXPROCS 4，共 4 个线程，2026-12-02。负载（1、5、15 分钟）开始前 2.46 2.14 1.43，结束后 3.07 2.43 1.94。

**最慢的一次写**（一个事务，或一条自动提交的语句），以及每项 30 秒里有多少次写报 `database is locked`：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 15.0 ms | 6.18 s | 3.13 s | 70.6 ms |
| 事务，64 个 goroutine，deferred | 1.16 s，5830116 次锁错误 | 942 ms，3436062 次锁错误 | 62.1 ms，1679838 次锁错误 | 1.33 s，2426834 次锁错误 |
| 事务，64 个 goroutine，`_txlock=immediate` | 18.6 ms | 4.83 s，1 次锁错误 | 4.73 s | 163 ms |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 162 ms | 5.01 s，57 次锁错误 | 5.01 s，75 次锁错误 | 1.88 s |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 168 ms | 5.01 s，20 次锁错误 | 5.01 s，31 次锁错误 | 1.88 s |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 101 ms | 5.01 s，266 次锁错误 | 5.01 s，237 次锁错误 | 2.93 s |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 325 ms | 5.01 s，268 次锁错误 | 5.07 s，228 次锁错误 | 3.74 s |

**每秒完成的写**，所有 goroutine 加起来：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 317k writes/s | 48595 writes/s | 32132 writes/s | 29177 writes/s |
| 事务，64 个 goroutine，deferred | 4430 writes/s | 3144 writes/s | 1606 writes/s | 1584 writes/s |
| 事务，64 个 goroutine，`_txlock=immediate` | 18600 writes/s | 13664 writes/s | 9076 writes/s | 9114 writes/s |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 436 writes/s | 366 writes/s | 370 writes/s | 360 writes/s |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 433 writes/s | 359 writes/s | 351 writes/s | 352 writes/s |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 1743 writes/s | 711 writes/s | 670 writes/s | 1656 writes/s |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 861 writes/s | 690 writes/s | 713 writes/s | 611 writes/s |

**WAL 最大到多大**。WAL 一直涨，说明检查点拷回去的比写进来的少，剩下那部分写入还没付出代价：

| 负载 | liustack/sqlite | mattn | modernc | ncruces |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 3.96 MiB | 5.64 GiB | 3.73 GiB | 3.39 GiB |
| 事务，64 个 goroutine，deferred | 208 MiB | 594 MiB | 306 MiB | 290 MiB |
| 事务，64 个 goroutine，`_txlock=immediate` | 3.93 MiB | 2.54 GiB | 1.69 GiB | 1.44 GiB |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 3.93 MiB | 62.0 MiB | 54.8 MiB | 69.7 MiB |
| 事务，64 个 goroutine，deferred，第一条就写，每个事务里做 2 ms 的事 | 3.94 MiB | 108 MiB | 104 MiB | 110 MiB |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 3.93 MiB | 4.23 MiB | 4.83 MiB | 3.99 MiB |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 3.93 MiB | 133 MiB | 137 MiB | 112 MiB |

<!-- /bench:contention-linux-amd64 -->

- **先读后写的 deferred 事务**在每个驱动上大多数都失败。WAL 模式下这种事务不能等写锁：别的写者一提交，它读到的快照就旧了。这种事务用 `_txlock=immediate` 开始。
- **用 `_txlock=immediate`，或者第一条语句就写**，本驱动没有一次写报 `database is locked`，最慢的一次 18.6 到 325 ms。同一个进程里的写者按到达顺序排队，一次写只等排在它前面的写。别的驱动里写者去抢 SQLite 的锁，两次尝试之间睡得越来越久：大多数写很快就过去了，少数几次一输再输，直到 busy timeout。mattn 在这样的场景里每一项都有写因此失败，modernc 只有一项没有，而同时大多数写只等了几毫秒。ncruces 一次也没有。
- **等待分得均匀**，所以写者排队时本驱动的中位数更长：每个事务里做 2 ms 的事时，中位数 146 ms，mattn 和 modernc 5.8 到 6.2 ms，第 99 百分位 160 ms，它们 2.5 到 2.6 秒。
- **每秒完成的写**：事务比 mattn 多 19% 到 41%，`synchronous=FULL` 下是 2.5 倍，自动提交的插入是 6.5 倍，因为组提交把它们合成一次提交。
- **别的驱动的 WAL 涨到了几 GB**，在这台机器上 30 秒内：mattn 自动提交插入时 5.64 GiB，`_txlock=immediate` 时 2.54 GiB，modernc 和 ncruces 1.44 到 3.73 GiB。SQLite 只在没有连接读 WAL 的那一刻把它从头写，而它们的 64 个写者全在 SQLite 里面，要么在事务中，要么在 busy handler 里重试，这一刻等不来。数据不会丢，但负载停了文件也不缩，一直占着磁盘。这样插入 30 秒后崩溃，再打开时第一次读，mattn 的库在 WAL 已进页缓存时要 2.2 秒，不在时 33 秒，modernc 是 1.7 秒和 19 秒，本驱动是 2.3 ms 和 63 ms（`TestReopenAfterCrash`，见 [bench/README.md](../bench/README.md)）。本驱动在写者进 SQLite 之前就让它们排队，每 1000 帧把 WAL 从头写：WAL 一直不到 4 MiB，deferred 事务时到了 208 MiB，因为 64 个叠在一起的读占满了 SQLite 的读者槽，到 64 MiB 上限时从头写可能失败（见 [architecture.zh-CN.md](architecture.zh-CN.md#wal-长度的上限)）。在 10 核的 Apple M4 上 mattn 的 WAL 只到 12 MiB，所以涨到多大取决于机器。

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
提交 `c5ba516`，Go 1.27.4，clang version 22.1.8 (https://github.com/llvm/llvm-project ca7933e47d3a3451d81e72ac174dcb5aa28b59d1)，AMD EPYC 7B13，Linux 7.0.0-1018-gcp x86_64，GOMAXPROCS 4，共 4 个线程，2026-12-06。取 10 轮的中位数，± 是它的 95% 置信区间。负载（1、5、15 分钟）开始前 2.05 1.86 1.58，结束后 4.74 4.83 4.22。

**引擎计算速度**：每项工作在一条连接、`:memory:` 上花的时间，越短越好。最后一列是 liustack/sqlite 比 C 多花的时间：

| 基准 | SQLite(C) | liustack/sqlite | 比 C 慢 |
| :-- | --: | --: | --: |
| 一条语句插入 100 万行 | **466 ms** ±2% | 529 ms ±1% | +14% |
| 给 100 万个文本建索引 | **394 ms** ±1% | 400 ms ±1% | +2% |
| 排序 100 万个文本 | **3.99 s** ±2% | 4.50 s ±1% | +13% |
| 100 万行分 1000 组求平均 | **312 ms** ±1% | 379 ms ±1% | +22% |
| 30 万行按主键连 100 万行的表 | **75.8 ms** ±1% | 87.6 ms ±1% | +16% |
| 递归 CTE 走 200 万步 | **450 ms** ±1% | 482 ms ±3% | +7% |
| 100 万个文本做 LIKE 和字符串函数 | **85.2 ms** ±0% | 89.2 ms ±5% | +5% |
| 生成并读取 30 万个 JSON 对象 | **422 ms** ±2% | 495 ms ±1% | +17% |
| 100 万个数算 sqrt、sin、log、pow | **163 ms** ±4% | 197 ms ±0% | +20% |
| 20 万篇文档里做 4 次 FTS5 搜索 | **2.95 ms** ±1% | 3.43 ms ±2% | +16% |
| 几何平均 | 206 ms | 232 ms | +13% |

**吞吐量**：所有线程加起来每秒完成多少次读或写，文件是 WAL 模式、10 万行，越高越好：

| 基准 | SQLite(C) | liustack/sqlite(直接调用) | liustack/sqlite(database/sql) | mattn(database/sql) |
| :-- | --: | --: | --: | --: |
| 1 个线程，每次按主键读一行 | 192k reads/s ±1% | **364k reads/s** ±2% | 279k reads/s ±2% | 104k reads/s ±1% |
| 8 个线程，每次按主键读一行 | 1091k reads/s ±4% | **1232k reads/s** ±5% | 932k reads/s ±5% | 427k reads/s ±4% |
| 64 个线程，每次按主键读一行 | 1066k reads/s ±10% | **1275k reads/s** ±4% | 932k reads/s ±3% | 431k reads/s ±3% |
| 1 个线程，每次按主键读一行，整个文件在缓存里 | 236k reads/s ±2% | **703k reads/s** ±1% | 459k reads/s ±4% | 116k reads/s ±2% |
| 8 个线程，每次按主键读一行，整个文件在缓存里 | 1365k reads/s ±7% | **2360k reads/s** ±5% | 1419k reads/s ±11% | 453k reads/s ±6% |
| 64 个线程，每次按主键读一行，整个文件在缓存里 | 1211k reads/s ±5% | **2046k reads/s** ±8% | 1239k reads/s ±3% | 312k reads/s ±5% |
| 8 个线程照上面读，同时另有 8 个线程在写 | 996k reads/s ±5% | 954k reads/s ±6% | 641k reads/s ±4% | 165k reads/s ±2% |
| 8 个线程，每次插入一行，同时另有 8 个线程在读 | 2923 writes/s ±26% | 18185 writes/s ±25% | **25366 writes/s** ±5% | 14546 writes/s ±5% |
| 64 个线程，每次插入一行，`synchronous=FULL` | 737 writes/s ±2% | 43280 writes/s ±3% | 44224 writes/s ±2% | 793 writes/s ±4% |

<!-- /bench:native-linux-amd64 -->

### darwin/arm64

<!-- bench:native-darwin-arm64 -->
提交 `d75c3b2`，Go 1.27.2，Homebrew clang version 22.1.8，Apple M4，Darwin 24.3.0 arm64，GOMAXPROCS 10，共 10 个线程，2026-12-01。取 10 轮的中位数，± 是它的 95% 置信区间。负载（1、5、15 分钟）开始前 2.54 2.86 3.22，结束后 9.05 8.36 7.30。

**引擎计算速度**：每项工作在一条连接、`:memory:` 上花的时间，越短越好。最后一列是 liustack/sqlite 比 C 多花的时间：

| 基准 | SQLite(C) | liustack/sqlite | 比 C 慢 |
| :-- | --: | --: | --: |
| 一条语句插入 100 万行 | **189 ms** ±2% | 241 ms ±0% | +28% |
| 给 100 万个文本建索引 | 206 ms ±5% | 215 ms ±2% | +4% |
| 排序 100 万个文本 | **1.58 s** ±4% | 1.76 s ±5% | +11% |
| 100 万行分 1000 组求平均 | **151 ms** ±3% | 197 ms ±2% | +30% |
| 30 万行按主键连 100 万行的表 | **35.8 ms** ±1% | 46.5 ms ±1% | +30% |
| 递归 CTE 走 200 万步 | **198 ms** ±1% | 242 ms ±1% | +22% |
| 100 万个文本做 LIKE 和字符串函数 | **46.4 ms** ±2% | 48.0 ms ±1% | +4% |
| 生成并读取 30 万个 JSON 对象 | **211 ms** ±1% | 231 ms ±1% | +10% |
| 100 万个数算 sqrt、sin、log、pow | **67.4 ms** ±2% | 89.4 ms ±1% | +33% |
| 20 万篇文档里做 4 次 FTS5 搜索 | **1.26 ms** ±2% | 1.85 ms ±1% | +47% |
| 几何平均 | 94.1 ms | 114 ms | +21% |

**吞吐量**：所有线程加起来每秒完成多少次读或写，文件是 WAL 模式、10 万行，越高越好：

| 基准 | SQLite(C) | liustack/sqlite(直接调用) | liustack/sqlite(database/sql) | mattn(database/sql) |
| :-- | --: | --: | --: | --: |
| 1 个线程，每次按主键读一行 | 665k reads/s ±4% | **1062k reads/s** ±5% | 799k reads/s ±9% | 324k reads/s ±5% |
| 8 个线程，每次按主键读一行 | 833k reads/s ±12% | 1527k reads/s ±11% | 1375k reads/s ±15% | 624k reads/s ±22% |
| 64 个线程，每次按主键读一行 | 772k reads/s ±7% | **1480k reads/s** ±7% | 1216k reads/s ±11% | 585k reads/s ±9% |
| 1 个线程，每次按主键读一行，整个文件在缓存里 | 885k reads/s ±1% | **2060k reads/s** ±5% | 1446k reads/s ±5% | 398k reads/s ±3% |
| 8 个线程，每次按主键读一行，整个文件在缓存里 | 1335k reads/s ±12% | **3800k reads/s** ±9% | 2814k reads/s ±11% | 731k reads/s ±13% |
| 64 个线程，每次按主键读一行，整个文件在缓存里 | 1146k reads/s ±6% | **2831k reads/s** ±11% | 2185k reads/s ±12% | 640k reads/s ±11% |
| 8 个线程照上面读，同时另有 8 个线程在写 | 497k reads/s ±17% | 495k reads/s ±12% | 462k reads/s ±7% | 247k reads/s ±10% |
| 8 个线程，每次插入一行，同时另有 8 个线程在读 | 16595 writes/s ±9% | 75391 writes/s ±8% | 70124 writes/s ±8% | 15322 writes/s ±7% |
| 64 个线程，每次插入一行，`synchronous=FULL` | 33899 writes/s ±17% | 544k writes/s ±13% | 516k writes/s ±16% | 42128 writes/s ±7% |

<!-- /bench:native-darwin-arm64 -->

从表里能看出：

- **引擎内部的计算**在 linux 上最多比 C 多花 21% 的时间，在 darwin 上最多 47%，几何平均分别是 15% 和 21%，建索引和 `LIKE` 与 C 相差不超过 7%：C 编成的 Go 汇编接近 clang 为本机生成的代码，但不如它。引擎用的还是 musl 的字符串和数学函数，数学函数编译时不开 fused multiply-add，这样每个平台算出的每一位都相同，而 C 程序用的是系统自带的。
- **单个读者**比 C 快：liustack/sqlite(直接调用) 每秒读的行数是 C 的 1.6 到 2.9 倍。C 里每次读都要用一次 `fcntl` 拿 WAL 的读锁，再用一次还回去，除非进程里另一个连接正拿着。liustack/sqlite 在最后一个读者离开后把锁多留约一毫秒，下一次读就不用系统调用（见 `internal/vfs`）。linux 虚拟机上系统调用最贵。
- **多个读者**在 linux 上读的行数比 C 多：liustack/sqlite(直接调用) 是 C 的 1.1 到 1.7 倍。这时 C 的读者之间共用读锁，也不用系统调用，所以单个读者时的优势少了一部分。darwin 上领先得更多，是 C 的 1.8 到 2.8 倍：那里 C 的读者约一半时间在等进程里管 WAL 锁的那把 pthread 互斥锁，几个线程一抢，macOS 就让它们进内核睡眠。liustack/sqlite 的读者只用一步原子操作加入进程已经拿着的锁，不等任何互斥锁。
- **通过 `database/sql`** 读比 liustack/sqlite(直接调用) 多花 11% 到 59% 的时间，差的是 `database/sql` 自己的开销，linux 上 8 个以上读者时这让 liustack/sqlite 是 C 的 85% 到 107%。mattn 也要付这份开销，外加一次 cgo 调用。连接会留着读查询的语句，所以每次查询不用重新编译（见 [docs/architecture.zh-CN.md](architecture.zh-CN.md#查询的语句留着复用)）。用 `*sql.Stmt` 的话每次查询都要拿 `*sql.DB` 的锁，在 `*sql.Conn` 上准备的也一样，所以基准里不用它。
- **读者旁边有写者**时，直接调用 liustack/sqlite 读出的行数和 C 差不多（linux 上是 C 的 98%，两边的区间有重叠，darwin 上 100%），通过 `database/sql` 在 linux 上是 62%，darwin 上 93%。旁边的写者插入的行数在 linux 上是 C 的 10 到 15 倍，darwin 上 4.2 到 4.5 倍。写者提交得越多，读者读得越少，换哪个驱动都一样：读者看到新的提交，就把手上的页丢掉重新读（见 [busy-cores.zh-CN.md](busy-cores.zh-CN.md#6-怎么量)）。mattn 同样通过 `database/sql`，在 linux 上插入的行数约是本驱动的一半，读的行数约四分之一。
- **写**是组提交起作用的地方：一次提交带上很多次插入，所以 64 个写者加 `synchronous=FULL` 时（C 的每个写者都要等自己的 fsync），liustack/sqlite 插入的行数是 C 的 15 到 69 倍。有读者在旁边时是 C 的 4.2 到 15 倍。

## 数字说明了什么

- **读**比 cgo 快：按主键读一行用一半左右的时间（linux 上 3.87 µs，别的驱动 7.29 到 9.58 µs），读 10 万行 37 ms，别的 55 到 83 ms，查一个用户和他的 400 条评论 493 µs，别的 833 µs 到 1.13 ms。调用引擎就是普通的 Go 调用，不用跨 cgo，而且同进程里另一个读正在进行或刚结束时，读事务不在内核里加锁（见 `internal/vfs`）。
- **多个写者**是组提交显出效果的地方：从 8 个写者起，一次提交带上许多条插入。64 个写者时每条插入 3.61 µs，别的驱动 22 到 30 µs（4 线程）。`synchronous=FULL` 下提交越贵差距越大：64 个写者时每条插入 31.4 µs，别的驱动 1.48 到 28.5 ms。在 Mac 上，modernc 在 64 个写者时把时间花在 SQLite 的忙等处理里，写者等得越久，它每次睡得越长。一个文件的写入不够用时，[scaling.zh-CN.md](scaling.zh-CN.md) 讲了是什么限制了它，以及多个文件能带来什么。
- **写者旁边的读者**（ReadWrite，4 线程）：本驱动给读者的服务最快（每次读 2.49 µs，别的 4.19 到 7.58 µs），写者也写得最多（每秒 4.02 万次，ncruces 2.58 万次，mattn 1.48 万次）。
- **单个写者**（Insert）两台机器上都和 mattn 接近。时间花在写 WAL 和 SQLite 协议要求的加锁上，每个驱动的系统调用都一样。
- **连表加分组**（Aggregate）全是引擎内部的计算，在 linux 上和 cgo 用时一样，在 darwin 上多用 14%：引擎是同一份 C，由 LLVM 编译，变成的 Go 汇编接近 clang 为本机生成的代码，但还不如它。
- **大文本**在 linux 上比 mattn 慢 10%（100 行 200 KB 的文本 9.23 ms，mattn 8.42 ms），比 modernc 和 ncruces 快。darwin 上 mattn 读得快 2%，本驱动和 ncruces 一样快，比 modernc 快。
- **内存分配**：数字直接拷进 `Scan` 的目标（`driver.RowsColumnScanner`，Go 1.27），不装进接口，所以扫描的分配次数是 mattn 和 modernc 的一半。
- **和 C 版 SQLite 比**，引擎内部的计算几何平均多花 15%（linux）和 21%（darwin）的时间。单个读者比 C 快，因为读不用为锁做系统调用。linux 上多个读者直接调用 liustack/sqlite 时读的行数比 C 多，通过 `database/sql` 是 C 的 85% 到 107%。64 个写者靠组提交插入的行数是 C 的 15 到 69 倍。linux 上读者旁边有写者时，直接调用读的行数是 C 的 98%，通过 `database/sql` 是 62%，写者插入的行数是 C 的 10 到 15 倍。
- **linux 上的 Point** 每次查询都含一次 `fstat`，每个驱动都一样：WAL 为空时（夹具刚拷出来就是这样），SQLite 在每次读开始时读一次数据库文件的大小。这台虚拟机上一次系统调用约 0.8 µs，这一行 linux 和 darwin 的差距大半来自这里。

## 自己再跑一遍

在安静的机器上 `make bench`，用 `benchrun publish` 生成 `bench/published/` 里的一组数据，再 `make bench-docs` 写出表格。步骤和选项见 [bench/README.md](../bench/README.md)。在共用机器上，单线程的测试绑到一个核上跑（`taskset`、`GOMAXPROCS=1`），并发的测试只在没有别的任务时跑。
