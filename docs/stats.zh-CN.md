---
summary: 'sqlite.Stats 能告诉你运行中程序的数据库过得怎么样，每个数字数的是什么，怎么读，以及它不包括什么'
read_when:
  - 想把驱动的数字放到状态页上，或者接进监控
  - 被问到 sqlite.Stats 的某个数字数的是什么，或者为什么归零了
  - 被问到 sqlite.Stats 有没有开销，会不会等写入
  - 改驱动计数的地方（stats.go，以及 writer.go、conn.go、stmt.go 里的计数）
audience: users
translatedFrom: 7fcee08ec46a
---

# 驱动的运行数据

[English](stats.md) · 简体中文

`sqlite.Stats()` 告诉你进程里的数据库过得怎么样：多久提交一次，写入之间互相等了多久，返回了哪些错误，WAL 有多长，SQLite 占了多少内存，每个队列积压了多少，复制追到了哪里。它就是给状态页准备的：

```go
http.HandleFunc("GET /debug/sqlite", func(w http.ResponseWriter, r *http.Request) {
	json.NewEncoder(w).Encode(sqlite.Stats())
})
```

它不用传参数，管整个进程。它不跑 SQL，也从不等写入：驱动在运行时顺手计数，`Stats` 只是把数读出来。想调多频繁都行，不会拖慢任何读写。

## 里面有什么

字段在 JSON 里还是 Go 的名字。时长是 `time.Duration`，在 JSON 里是纳秒数，名字以 `Time` 结尾。大小以 `Bytes` 结尾。计数器从进程启动开始数，只增不减。下面标了「当前值」的，是此刻的值。

`Memory` 是 SQLite 的内存，整个进程只有一份：

| 字段 | 是什么 |
| --- | --- |
| `InUseBytes` | SQLite 的堆此刻占着的内存：缓存的页、语句，以及其他。释放了的块，只要堆还留着备用，也算在内。当前值。 |
| `HighWaterBytes` | 进程启动以来它占得最多的时候。 |

`Files` 里，驱动此刻打开着的每个数据库文件各有一项，按 `Path` 排序。每一项有：

| 字段 | 数的是什么 |
| --- | --- |
| `Writes.Commits` | 改了行并且提交了的事务：合并提交的每一批，以及每个单独跑的写入或事务。只改了表结构的不算。 |
| `Writes.Merged` | 合并提交放进同一批、一起提交的写入。 |
| `Writes.CommitTime` | 这些提交花的时间：一批或一个事务的 `COMMIT`，以及单独跑的写入的全部时间，因为提交就在里面。 |
| `Writes.LockWaits` | 写入、事务或者复制器发现文件的写锁被占着、于是去等的次数。 |
| `Writes.LockWaitTime` | 它们等了多久：等到拿到锁，或者等到某一批把它的写入接走，或者等到放弃。 |
| `Writes.Busy` | 返回 `database is locked`（`SQLITE_BUSY`）的调用。它们也算在 `Errors.Other` 里。 |
| `WAL.Checkpoints` | 驱动做的检查点：每 `wal_autocheckpoint` 页一次的，以及 WAL 超过 `_wal_limit` 时让它从头写的。 |
| `WAL.CheckpointTime` | 它们花的时间。这期间文件的写者都在等。 |
| `WAL.SizeBytes` | 最后一次写入之后 WAL 有多长，从头开始写之后是 0。当前值。 |
| `Errors.Full`、`IO`、`Corrupt`、`Constraint` | 调用返回的错误，按错误码分：磁盘满了，文件读不了或写不了，文件坏了，约束没通过。 |
| `Errors.Other`、`OtherCodes` | 其他所有错误，以及每种错误码各有多少，用 `codes.go` 里的名字：`{"BUSY": 2, "ERROR": 5}`。 |
| `Statements.Hits`、`Misses` | `Query` 和 `Exec` 的调用里，找到连接留着的语句的次数，和重新预编译的次数（[query-cache.zh-CN.md](query-cache.zh-CN.md)）。 |
| `Queues` | 这个进程在这个文件上打开的 `queue` 包的队列，先按表再按名字排序。 |
| `Replica` | 这个文件的复制情况，和 `replica` 包的 `Status` 说的一样。进程没有复制这个文件时是 `null`。 |

context 结束导致的错误不算进 `Errors`。

队列的数字来自它最近一轮清理，清理最多一分钟一次（[queue.zh-CN.md](queue.zh-CN.md#stats)）。`AsOf` 是这些数字是什么时候数的，还没跑过一轮时是零值时间：一个只发布的进程，要在用了队列一分钟之后才第一次数。`Subs` 里每个订阅有一项，内容和 `q.Stats` 给的一样。想要此刻的数字，调 `q.Stats(ctx)`。

## 怎么读

- 速率就是两次读到的计数器之差，除以两次之间隔了多久。
- 每个字段都是单独读的，所以同一份数据里的字段不是同一时刻的。`Stats` 运行时正好结束的一次提交，可能已经算进 `Commits`，还没算进 `Merged`。
- `CommitTime / Commits` 大约就是一次提交的成本。它变大，说明磁盘变慢了。
- `LockWaitTime / LockWaits` 是一个写入要等其他写入多久。`Busy` 不是 0，说明有写入等过了 `busy_timeout`：见 [database-is-locked.zh-CN.md](database-is-locked.zh-CN.md)。
- 拿 `Merged` 和 `Commits` 比，能看出合并提交分摊了多少：每次只有一个写者时它一直是 0。
- `Misses` 和 `Hits` 涨得一样快，说明查询的 SQL 每次都不一样，比如长度不同的 `IN` 列表。
- `WAL.SizeBytes` 一直在涨，说明有读占着 WAL：见 [wal-growth.zh-CN.md](wal-growth.zh-CN.md)。
- 队列的 `OldestWaitTime` 一直在涨，说明没有哪个 `Consume` 跟得上这个订阅。
- 副本的 `UploadedTXID` 一直落后于 `StagedTXID`，`PendingBytes` 又一直在涨，说明连不上存储：`UploadError` 会说原因。

## 它不包括什么

- **已经不开着的文件。** 文件的最后一个连接关闭后，它就从列表里消失，数字也一起没了，再打开时计数器从零开始。`sqlite.Open` 的连接池会关掉闲置 5 分钟的连接，所以 5 分钟没人用的数据库不会出现在列表里。
- **其他进程。** 只数这个进程的调用。
- **一部分检查点。** 开了复制的文件由它的复制器做检查点，程序自己发的 `PRAGMA wal_checkpoint` 也不算。
- **少数提交的时间。** 用 `Query` 跑的写入，比如 `INSERT ... RETURNING`，在它的 rows 关闭时才提交：它算进 `Commits`，但不算时间。
- **预编译的语句。** 程序自己的 `*sql.Stmt` 不算进 `Statements`：它本来就只预编译一次。
- **只是被附加的文件。** 用 `ATTACH` 附加到某个连接上的文件，附加期间会出现在列表里，写它的操作算在那个连接自己的文件上。
