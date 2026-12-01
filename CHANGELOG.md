# Changelog

What changed in each release, for the people who use the driver. Upgrade with `go get github.com/liustack/sqlite@latest`.

## Unreleased

- **The queries the driver keeps hold 512 KiB a connection at most.** A program whose queries carry a long list of values in their SQL, as `IN (?, ?, ...)` with a different count each time, made each connection keep up to 64 of them, which could hold megabytes on each connection of the pool. A connection now lets go of the queries used longest ago once they hold 512 KiB, and keeps no query that holds more than 64 KiB.
- **`db.Exec` of a write no longer prepares it on every call.** The driver keeps the statement of an `Exec` of one write on its connection, as it already did for queries, up to 64 and 512 KiB a connection, and runs it again for the same SQL. It keeps one only where SQLite's settings cannot change under it: on a connection that never ran a PRAGMA that sets something, `ATTACH` or a temporary object, and only for a write of the main database that fires no trigger that writes. Any other write is prepared each time, as before.
- **`Exec` of a statement whose rows are open no longer starts its rows again.** On a `sql.Conn` or in a transaction, a `*sql.Stmt` could be run with `Exec` while rows of its `Query` were open: the `Exec` ran the statement under its rows, and the rows then started again from the first, so the program read rows twice. Such an `Exec` now fails without running, as a second `Query` of the statement already did.
- **A query whose plan depends on an argument is no longer prepared twice on every call.** The driver cleared the arguments of a statement before each run, and SQLite 3.54.1 then prepares a statement again whenever its plan looked at the value of a parameter, even for the same values. That is common: a column compared with `=` beside an `ORDER BY` or a `min()`, as in `SELECT ... WHERE user_id = ? ORDER BY created`. Such a query was prepared twice on every call and never kept by the driver, and a program's own `*sql.Stmt` of it was prepared again on every run. The driver now only binds the new arguments, and SQLite prepares again only when a value may call for another plan. A statement SQLite already had to prepare again is still cleared first: a bug of SQLite 3.54.1 could otherwise run it with the plan made for its last arguments.
- **A write no longer reports success on a connection whose transaction is about to be rolled back.** When the driver could not roll back a failed batch of merged writes (it ran out of memory doing so), the connection kept that transaction open until it was closed, which rolls it back. A program that held the connection with a `sql.Conn` could still write on it: the write returned success, and was gone once the connection closed. Every call on such a connection now returns `driver.ErrBadConn` without running, and `database/sql` closes the `sql.Conn`. While rows of that `sql.Conn` are open, the call returns an error that says so instead, and the connection keeps the write lock until the program closes those rows and the `sql.Conn`.
- **A call on a `sql.Conn` that can no longer be used no longer hangs while rows or a transaction of it are open.** After a panic in the driver, an I/O error, a full disk or running out of memory, a call on the connection returned `driver.ErrBadConn`, and `database/sql` then closed the `sql.Conn` before the call returned. That close waits for the open rows and the open transaction of the `sql.Conn`, so a program that closes its rows or ends its transaction after the call never got the call back, as with a `PingContext` of the `sql.Conn` after `SQLITE_FULL` in its transaction. Such a call now returns an error that says the connection is still held, and runs nothing. Once the rows are closed and the transaction is over, the next call closes the `sql.Conn`.
- **An `Exec` with too many arguments no longer fails after it wrote.** `db.Exec("INSERT INTO t VALUES (?)", 1, 2)` inserted the row, committed it, and then returned `more arguments than parameters`, so the program took it for a write that failed while the row was in the database. The same went for a named argument too many, as `sql.Named("b", 2)` beside `sql.Named("a", 1)` for `VALUES (:a)`. The last statement of an `Exec` now gets every argument left, and one too many fails it before it runs, as one too few already did. In an `Exec` of several statements, the statements before the one that fails stay done, as with any other error. Two arguments for one parameter, a name given twice or a name and the number of its parameter (`:a` and `?1`), now fail the statement before it runs as well: a prepared statement or a query kept the last of them without a word.
- **A query or a prepared statement refused for holding several statements no longer applies the ones after the first.** To find out whether more than one statement was there, the driver prepared the next one, and SQLite applies a PRAGMA that sets something as it prepares it: `db.Query("SELECT 1; PRAGMA temp_store=MEMORY")` failed, and had dropped the temporary tables of the connection. The driver now reads the rest of the text as SQLite's tokenizer does, and prepares nothing of it.
- **Rows left open on a connection no longer fail the writes of other goroutines.** A connection that still had the rows of a query of no table open (`SELECT 1`, `VALUES`), on a `sql.Conn` for example, could run the merged writes of other goroutines as it gave the write lock back. When the context of those rows ended meanwhile, those writes failed with `interrupted` or `SQLITE_ABORT_ROLLBACK`, though their own contexts had not ended. Such a connection now leaves the merged writes to another.
- **Read-only transactions are as fast as plain ones.** A transaction begun with `sql.TxOptions{ReadOnly: true}` turned SQLite's `query_only` on and off with a PRAGMA, which made SQLite prepare every statement of the connection again and the driver let go of the queries it kept. The driver now sets the flag itself and keeps them. A transaction of three reads by key takes 38% less time on one goroutine and 26% less with eight, on a Mac.

## v0.2.1 (2026-11-30)

- **A connection that breaks no longer keeps the database locked.** After a panic in the driver's own code under SQLite, a bug of the driver, the connection was dropped with its files open and its locks held. When it was in a transaction, every write of the process, and of other processes, failed with `database is locked` until the process ended. The driver now closes the files SQLite opened for the connection, which gives back its locks as the end of its process would.

## v0.2.0 (2026-11-30)

- **The driver now chooses WAL mode and `BEGIN IMMEDIATE`, and `sqlite.Open` sets up the pool.** A database opened with nothing but its name is put in WAL mode, and its transactions start with `BEGIN IMMEDIATE`, so a transaction that reads and then writes waits its turn instead of failing with `database is locked`. Before, both had to be asked for in the name of the database (`_pragma=journal_mode(WAL)&_txlock=immediate`). `sqlite.Open("app.db")` opens a database with a pool of up to 128 connections that are kept when idle, and `sqlite.OptimizePool(db)` gives that pool to a `*sql.DB` that something else opened. **What changes for a program that asked for neither:** its file is converted to WAL mode the next time it is opened, when it can be (a file in a directory that cannot be written opens as it is), and a transaction started with a plain `db.Begin()` holds the write lock from `BEGIN`, also when it only reads, so start those with `sql.TxOptions{ReadOnly: true}`: one that runs for longer than `busy_timeout` makes the writers that wait for it fail with `database is locked`. A commit over several attached databases is no longer atomic across the files after a power loss, which is SQLite's rule for WAL. `_txlock=deferred` and `_pragma=journal_mode(delete)` give back what was.
- **Connections that open a new database at the same time all open.** With `_pragma=journal_mode(WAL)` every connection asks for WAL as it opens, and SQLite gives one that asks while another changes the mode `database is locked` without waiting. A program that started with several goroutines, or several processes, on a new file could fail its first calls with `sqlite: PRAGMA journal_mode(WAL): database is locked`. The connections of a process now ask one after the other, and one that another process was ahead of asks again.
- **A write that SQLite refuses no longer keeps the other writers out.** A transaction on a connection that cannot write (`mode=ro`, `PRAGMA query_only`), or one that read first and then wrote after another connection had written (`_txlock=deferred`), kept the driver's write lock from the write that was refused until the transaction ended. Every other write waited for it, and failed with `database is locked` after `busy_timeout`. The lock is now held only while SQLite has a write transaction open on the connection.
- **On Windows, a database opens while another program has its `-shm` file open for a moment**, as a virus scanner or an indexer does. The open of the database file and of the WAL already waited for such a program, the open of the `-shm` did not: it failed with `unable to open database file`, also when the program closed the database and opened it again while the scanner held the `-shm` being deleted. When the scanner let others read the file and not write it, the database opened and every write of the process failed with `attempt to write a readonly database` until the last connection closed. SQLite's own code for Windows has the same gap.
- **A queue of messages kept in the database: the new `queue` package.** `Push` a message with the database or inside your own transaction, `Pop` it in another goroutine and `Ack` it. A handler that needs longer than the time limit asks for more with `Extend`. A consumer that empties a backlog takes and confirms a batch with one write each (`PopN`, `AckAll`). A message that was committed stays until it is confirmed, through a crash too, and one whose handler fails or hangs is handed out again. See [docs/queue.md](docs/queue.md). How it compares with RabbitMQ, BullMQ and honker on one machine, in speed and in safety: [docs/queue-compared.md](docs/queue-compared.md).
- **A write beside the open rows of `INSERT ... RETURNING` no longer ends in `database is locked`.** A connection that ran another write while it still had such rows open gave the write lock back before SQLite had committed. The next writer then waited the whole `busy_timeout`, whatever its context said, and failed. The lock is now kept until the rows are closed.
- **Without WAL, a read or a new connection beside writers no longer waits out `busy_timeout`.** In the default rollback journal mode, a connection that found the file locked by a writer of its own process slept and looked again, and could miss every gap between commits: beside 8 goroutines that write, the first statement of a new connection failed with `database is locked` after 5 s, and a read could take seconds. It is now woken as the writer finishes, the writer that waits for readers is woken as they finish, and a connection that has waited half its `busy_timeout` goes before the next writer. WAL mode never had this.
- **A context that is done ends the wait for a lock another process holds.** The call returned `database is locked` once the whole `busy_timeout` had passed. It now returns the context's error at once, in `BeginTx` and when a connection opens too.
- **A `BEGIN` run with `db.Exec` and never ended no longer keeps the other writers out.** Its connection waited in the pool of `database/sql` with the write lock until it was next used, and a write on another connection got `database is locked` meanwhile. The connection is now closed as it goes back to the pool, which rolls the transaction back. Run a transaction with `db.BeginTx`, or on a `sql.Conn`.
- **A connection closed with rows or a statement still open is closed.** Only a program that uses the driver without `database/sql` can do that. The connection stayed open, and with the rows of a write open no other connection could write the file again. A call on a closed connection, or on its rows, statements and transaction, now returns an error: some crashed the program.
- **A statement prepared on a `sql.Conn` can be closed before its rows.** The next `Scan` panicked, and the `Close` of the rows then never returned. The rows now go on to their end.

## v0.1.8 (2026-11-21)

- **windows/arm64 is supported ([#2](https://github.com/liustack/sqlite/issues/2)).** Before, the package built on windows/arm64 but registered no driver, so a program failed at run time with `sql: unknown driver "sqlite"`. Every push is now tested on a Windows on Arm machine. Thanks to @ourongxing.
- **Other targets stop the build.** On freebsd, 32-bit or riscv64 the package built with no driver, so a program failed only when it opened a database. The build now stops with one error that lists the supported targets.
- **`PRAGMA optimize` takes the write lock.** It may run ANALYZE, which the driver ran without its write lock, so it failed with `SQLITE_BUSY` while another connection of the process wrote. `PRAGMA optimize` with a mask, as SQLite advises for a long-lived connection, no longer stops the connection from joining batches. `_pragma=optimize` in the DSN is refused with an error that says to run it with `Exec`.
- **ATTACH of a replicated file is refused.** Writes through the attached name went around the replicator and its checkpoints, so it could only stage a full copy of the file. Two databases can each have their own replicator.
- **The replicator stages beside a long write transaction** instead of waiting for its lock.
- **A reader finds a mapped region of the WAL index without a mutex**, so readers that fill every core no longer wait on each other there.

## v0.1.7 (2026-11-19)

- **A writer beside readers that keep every core busy is not starved**, and a pool of connections reads as fast as in v0.1.5 again. Both broke in v0.1.6, which is retracted.
- **The replicator checkpoints every 4000 frames beside a reader** that holds its snapshot open, instead of letting the WAL grow.

## v0.1.6 (2026-11-18), retracted

- Readers of one process no longer wait for each other on the WAL index, and each connection has its own arena of the C heap. Beside readers that keep every core busy, a writer wrote 1 900 rows a second, and a pool of connections read about 8% slower than in v0.1.5. Use v0.1.7.

## v0.1.5 (2026-11-18)

- **Group commit never runs a statement twice.** When a failure ends a batch, the statements that ran get `SQLITE_ABORT_ROLLBACK` and only those that never reached SQLite are queued again. A Go function never runs twice for one statement.
- **A failed sync stops the WAL or rollback journal** instead of checkpointing frames the disk may have lost. Calls fail until the file can open again safely. See [architecture.md](docs/architecture.md).
- **A connection is dropped after out of memory, an I/O error or a full disk**, and a call can leave a batch when its context ends.
- **Writers take the lock in the order they came.** A write from a read transaction fails at once when the lock is held, instead of waiting.
- `_wal_limit` starts the WAL over once it passes the limit. Automatic checkpoints run each `wal_autocheckpoint` frames.
- `sqlite.Error` is exported with its primary and extended result codes.
- Read queries keep their prepared statements on their connection. The engine is built with a trained profile and compares strings eight bytes at a time.
- Power losses are tested on Windows and on a machine that replicates.

## v0.1.4 (2026-11-07)

- The replicator stages and checkpoints as the writers commit, and checkpoints every 4000 frames by default.
- `Close` uploads what it staged while uploads were stopped.
- Fixes from a full review of the driver, the extensions and the replicator.

## v0.1.3 (2026-11-05)

- **Replication to S3** (AWS S3, R2, MinIO): `replica.New` and `replica.Restore`, compaction, snapshots and retention, and a staging limit while the store is down. See [replication.md](docs/replication.md).
- Go aggregate and window functions, read-only and writable virtual tables in Go, and `ext/series`, `ext/csv`, `ext/unicode`, `ext/vec`.
- Large values are read straight from their overflow pages. Memory SQLite frees goes back to the system.

## v0.1.2 (2026-11-05)

- Go 1.26.6 to 1.27 are supported, and the build stops on a newer Go (`-tags sqlite_anygo` builds anyway).
- The `modeof` and `readonly_shm` URI parameters.

## v0.1.1 (2026-11-05)

- windows/amd64: files, locks and WAL as SQLite's os_win keeps them.

## v0.1.0 (2026-11-04)

- First release: SQLite 3.54.1 for `database/sql` with no cgo, on linux and darwin, amd64 and arm64, with group commit.
