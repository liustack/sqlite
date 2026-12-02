---
summary: 'What sqlite.Stats tells about the databases of a running program, what each number counts, how to read them, and what they leave out'
read_when:
  - Putting the numbers of the driver on a status page, or into metrics
  - Asked what a number of sqlite.Stats counts, or why it went back to zero
  - Asked whether sqlite.Stats costs anything, or can wait for a write
  - Changing what the driver counts (stats.go, and the counters in writer.go, conn.go and stmt.go)
audience: users
---

# The numbers of the driver

English · [简体中文](stats.zh-CN.md)

`sqlite.Stats()` tells how the databases of your process are doing: how often they commit, how long writes wait for each other, which errors came back, how long the WAL is, how much memory SQLite holds, how far behind each queue is and how far replication got. It is made for a status page:

```go
http.HandleFunc("GET /debug/sqlite", func(w http.ResponseWriter, r *http.Request) {
	json.NewEncoder(w).Encode(sqlite.Stats())
})
```

It takes no argument and covers the whole process. It runs no SQL and never waits for a write: the driver counts as it runs, and `Stats` reads the counts. Calling it as often as you like slows no read or write.

## What is in it

The fields keep their Go names in JSON. A duration is a `time.Duration`, a number of nanoseconds in JSON, and its name ends in `Time`. On Windows the clock these durations are read on moves in steps of the system timer, up to 15.6 ms: one commit, wait or checkpoint can be off by up to a step (a short one often counts 0), and only a sum over many of them is close. A size ends in `Bytes`. A counter counts from the start of the process and only grows. A gauge, marked below, is a value of now.

`Memory` is SQLite's memory, once for the whole process:

| Field | What it is |
| --- | --- |
| `InUseBytes` | The memory SQLite's heap holds now: cached pages, statements, the rest. Freed blocks count while the heap keeps them for reuse. A gauge. |
| `HighWaterBytes` | The most it held since the process started. |

`Files` has one entry for each database file the driver has open now, sorted by `Path`. Each has:

| Field | What it counts |
| --- | --- |
| `Writes.Commits` | Transactions that changed rows and committed: each batch of group commit, and each write or transaction that ran on its own. One that only changed the schema is not counted. Rows are those SQLite counts for the connection (`total_changes()`), which tells neither the database they are in nor whether a `ROLLBACK TO` undid them: a transaction that wrote only temporary tables counts, and so does one whose rows a `ROLLBACK TO` all undid. |
| `Writes.Merged` | Writes that ran without an error in the batches of group commit that `Commits` counts. |
| `Writes.CommitTime` | The time of those commits: the `COMMIT` of a batch or of a transaction, and the whole of a write that ran alone, since its commit is part of it. |
| `Writes.LockWaits` | Times a write, a transaction or the replicator found the write lock of the file held, and waited. |
| `Writes.LockWaitTime` | How long they waited: until they had the lock, a batch took their write, or they gave up. |
| `Writes.Busy` | Calls that returned `database is locked` (`SQLITE_BUSY`). They are in `Errors.Other` too. |
| `WAL.Checkpoints` | Checkpoints the driver ran, those that failed too: one each `wal_autocheckpoint` pages, one more when another process wrote meanwhile and the WAL did not start over, and those that start the WAL over past `_wal_limit`. |
| `WAL.CheckpointTime` | The time they took. Writers of the file wait meanwhile. |
| `WAL.SizeBytes` | How long the WAL was as the last write left it, 0 once the driver started it over. A gauge. |
| `Errors.Full`, `IO`, `Corrupt`, `Constraint` | Errors that calls returned, by code: a full disk, a file that could not be read or written, a damaged file, a constraint that failed. |
| `Errors.Other`, `OtherCodes` | Every other error, and how many of each code, by its name in `codes.go`: `{"BUSY": 2, "ERROR": 5}`. |
| `Statements.Hits`, `Misses` | Calls of `Query` and `Exec` that found their statement kept by their connection, and those that prepared it ([query-cache.md](query-cache.md)). |
| `Queues` | The queues of package `queue` that this process opened on the file with a `*sql.DB` that has a connection to it now, by table and then name. A queue two of them opened is listed once, with the later count. |
| `Replica` | How replication of the file stands, as `Status` of package `replica` says. `null` when this process does not replicate it. |

`Errors` counts only errors of SQLite. The error of a context that ended is not counted, nor an error of the driver itself, such as a transaction that already ended or an argument it cannot bind.

A queue's numbers come from its last round of cleanup, which runs at most once a minute ([queue.md](queue.md#stats)). `AsOf` says when they were counted, and stays the zero time until a round has run: a process that only publishes counts first when it publishes a minute or more after it opened the queue, so not at all when it stops before that. `Subs` has, for each subscription, what `q.Stats` gives. For numbers of now, call `q.Stats(ctx)`.

## Reading it

- A rate is the difference of a counter between two reports, divided by the time between them.
- Each field is read on its own, so the fields of one report are not of one instant. A commit that ends while `Stats` runs may be in `Commits` and not yet in `Merged`.
- `CommitTime / Commits` is about what a commit costs. When it grows, the disk got slower.
- `LockWaitTime / LockWaits` is how long a write waits for the others. When `Busy` is not 0, calls got `database is locked`: a lock stayed held past `busy_timeout`, or SQLite gave up at once, as with a `busy_timeout` of 0. See [database-is-locked.md](database-is-locked.md).
- `Merged` against `Commits` shows how much group commit shares: with one writer at a time it stays at 0.
- `Misses` that grow as fast as `Hits` come from queries whose SQL differs each time, such as `IN` lists of different lengths.
- A `WAL.SizeBytes` that keeps growing means reads hold the WAL: see [wal-growth.md](wal-growth.md).
- A queue's `OldestWaitTime` that grows means no `Consume` keeps up with the subscription.
- A replica whose `UploadedTXID` stays behind `StagedTXID` while `PendingBytes` grows cannot reach its store: `UploadError` says why.

## What it leaves out

- **Files no longer open.** A file drops out once its last connection closes, its numbers with it, and when it opens again its counters start from zero. A replicated file stays while its replicator runs. The pool of `sqlite.Open` closes a connection that was idle for 5 minutes, so a database no one used for that long is not listed. A queue drops out with the last connection of its `*sql.DB` to the file.
- **Other processes.** Only the calls of this process are counted.
- **Some checkpoints.** Those of a replicated file, which its replicator runs, those SQLite runs for a connection with an attached database, and a program's own `PRAGMA wal_checkpoint` are not counted.
- **The time of a few commits.** A write run with `Query` commits inside `Query` or the reading of its rows: a `COMMIT` in `Query` itself, an `INSERT ... RETURNING` as its rows are read to the end or close. It counts in `Commits` once its rows close, without its time.
- **The WAL between writes.** `WAL.SizeBytes` is 0 until the process first writes to the file in WAL mode, and then changes only as a write ends: a checkpoint of the replicator shows at the next write, and a file that leaves WAL mode keeps its last length.
- **Prepared statements.** A `*sql.Stmt` of the program is not in `Statements`: it is prepared once by design.
- **A file only attached.** A file attached to a connection with `ATTACH` is listed while it is attached, and the writes to it count on the file of the connection.
