---
summary: 'Why SQLite answers database is locked, what the driver does about it, how to write your transactions so that they do not get it, when it can still come and what to do then'
read_when:
  - Seeing database is locked or SQLITE_BUSY
  - Deciding whether to change how transactions start (_txlock)
  - Writing a transaction that reads and then writes
  - Asked whether SQLite can take many writers at once
audience: users
---

# database is locked

English · [简体中文](database-is-locked.zh-CN.md)

With this driver, the writers of your program wait their turn instead of failing with `database is locked`. The driver opens the database for that on its own: in WAL mode, with transactions that take the write lock at `BEGIN`. What is left to you is to start transactions that only read as read-only, and to keep write transactions short. This page says why, and what is left.

## Why SQLite says it

SQLite lets one connection write a database at a time. A connection that wants to write while another does gets `SQLITE_BUSY`, which reads `database is locked`. With `busy_timeout` set, it sleeps and tries again instead, up to that long. With other drivers every connection of your program races for the lock this way, so under load one that keeps losing waits the whole timeout and fails, while the others wait a few milliseconds.

There is a second case that no timeout helps. In WAL mode a transaction reads from a snapshot of the database. When it has read and then wants to write, and another connection committed since it read, its snapshot is old: SQLite refuses the write at once (`SQLITE_BUSY_SNAPSHOT`), since a write made from old data could undo that commit. Waiting longer does not change that.

## What the driver does

Inside one process the writers queue in Go, in the order they came, and the write lock goes to the next one as soon as a writer is done. A write waits for the writes ahead of it, up to `busy_timeout` (5 s by default), and not longer because it was unlucky. Writes outside a transaction that come at the same time are committed together ([group commit](group-commit.md)), so the queue moves faster than one commit per write.

Another process is not in that queue. Between processes there is only SQLite's lock, which tells no one when it is let go. SQLite's own busy handler sleeps 1, 2, 5 and up to 100 ms between tries, and beside a process that writes all the time it mostly wakes while that process holds the lock again. So when another process holds the lock, the next writer of this process tries again every millisecond, and gets in at the other process's next pause. It still fails once its `busy_timeout` has passed on the clock. A connection opened on another database that only attaches this file is not in the queue either, and waits as SQLite does.

## What your code does

Open the database:

```go
db, err := sqlite.Open("app.db")
```

The driver puts the file in WAL mode and starts a transaction with `BEGIN IMMEDIATE`, with `sql.Open("sqlite", "app.db")` too. A name that says `_pragma=journal_mode(delete)` or `_txlock=deferred` gets what it says.

**A write on its own** (`db.Exec` of an `INSERT`, `UPDATE` or `DELETE`) needs nothing more.

**A transaction that reads and then writes** waits its turn for the write lock at `BEGIN`, so nothing can commit between its read and its write, and it never fails halfway:

```go
func buy(ctx context.Context, db *sql.DB, item, qty int) error {
	tx, err := db.BeginTx(ctx, nil) // waits here for the write lock
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var stock int
	if err := tx.QueryRowContext(ctx, `SELECT stock FROM items WHERE id = ?`, item).Scan(&stock); err != nil {
		return err
	}
	if stock < qty {
		return errSoldOut
	}
	if _, err := tx.ExecContext(ctx, `UPDATE items SET stock = stock - ? WHERE id = ?`, qty, item); err != nil {
		return err
	}
	return tx.Commit()
}
```

With `_txlock=deferred`, which is how SQLite starts a transaction on its own, this transaction starts as a reader, and its `UPDATE` fails at once when another connection holds the write lock or has committed since the `SELECT`. With 64 goroutines that call it at once, most calls fail, with every driver (see [benchmarks.md](benchmarks.md#many-writers-at-once)). That is why the driver does not start transactions that way. A transaction whose first statement writes is safe either way, as it takes the lock before it reads anything.

**A transaction that only reads** says so:

```go
tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
```

It takes no write lock and waits for no writer. A plain `db.Begin()` takes the write lock at `BEGIN`, even if it then only reads, and until it ends every writer waits for it, as does every other transaction started that way. Such reads run one after the other, and one that runs for longer than `busy_timeout`, as a report or an export does, makes the writers that wait for it fail with `database is locked`.

**Keep write transactions short.** A transaction holds the write lock from `BEGIN` to `COMMIT`, and every other writer waits for it. Call other services, and do slow work, before `BEGIN` or after `COMMIT`. A statement that writes and gives rows (`INSERT ... RETURNING`) holds the lock the same way, from the call until its rows are read to the end or closed: read them at once and close them. A schema change or a backfill that runs for long is such a transaction too: [migrations.md](migrations.md) says which ones are, and how to run them.

**Give the wait a deadline when you need one.** The wait for the write lock ends when the context of the call is done, with the context's error. So does the wait for a lock that another process holds.

## When it can still come

With the above, `database is locked` (`sqlite.BUSY`) means one of these:

- **Writes came faster than the disk can commit them**, for longer than `busy_timeout`. That is real overload: answer the request with an error that says to try again later, or let fewer writes in. A longer `busy_timeout` (`_pragma=busy_timeout(10000)`) only waits longer for the same disk. It must still be far above the time of several checkpoints, since a slow disk also stretches the wait for the lock: a write waits for the checkpoint that is running, for the writes ahead of it, and for the checkpoints those writes bring, and a checkpoint syncs the database file. Divide `WAL.CheckpointTime` by `WAL.Checkpoints` from `sqlite.Stats()` to see how long one takes ([wal-growth.md](wal-growth.md#how-to-keep-it-small)).
- **Another process writes the same file**, as a cron job, a migration or the `sqlite3` shell. The driver is meant for one database file per process, and the queue of writers is inside that process. When both processes use this driver on a database in WAL mode, a short transaction of either gets the lock within a fraction of a second while the other writes at full speed, where it could wait seconds or its whole `busy_timeout`: each tries again every millisecond. On a disk that syncs slowly, a write of either can still wait for a checkpoint or two, as a checkpoint syncs the database file: on some Windows machines one takes close to a second. Divide `WAL.CheckpointTime` by `WAL.Checkpoints` from `sqlite.Stats()` to see how long one takes. Two processes that both write without a pause for long are not what the driver is for: the WAL may then never start over and keep growing ([wal-growth.md](wal-growth.md#when-it-still-grows)), and the waits grow with it. A long transaction is another matter. While a migration holds the write lock, as one that builds an index or updates a large table in one transaction, every write of your server waits for it, and fails with `database is locked` once it has waited its `busy_timeout`. Split a migration into short transactions, of a few thousand rows each, or run it while your server does not write. A process on another driver, the `sqlite3` shell or another tool sleeps between tries as SQLite does: while this process writes at full speed it may wait its whole `busy_timeout`, and it gets no promise about `database is locked`. SQLite's locks still keep the data safe. Give such a process a `busy_timeout` too, `.timeout 5000` in the shell: without one, the shell fails with `database is locked` at once whenever the server holds the lock. On one machine, a shell write beside a server writing 10,000 rows a second failed about one time in three without `.timeout`. With `.timeout 5000` it never failed in 700 tries, from a light load up to the server writing as fast as it could, and waited 2.4 seconds at most. Keep its transactions short.
- **The database was opened with `_txlock=deferred`, and a transaction read before it wrote.** Run the whole transaction again from `BEGIN`, not only the statement that failed, or better, leave `_txlock=deferred` out.
- **A transaction that was not marked read-only runs for longer than `busy_timeout`**, as a report or an export started with a plain `db.Begin()`. It holds the write lock all that time. Start it with `sql.TxOptions{ReadOnly: true}`.
- **A goroutine with a transaction open writes with `db` and not with `tx`.** That write is on another connection, and waits for the lock its own transaction holds. Run every statement on `tx` until the transaction ends.
- **A connection has another database attached** (`ATTACH`). Its transactions, except those marked read-only, take the write lock of every attached file as they begin, so the writers of those files wait for it as well.
- **`busy_timeout` is 0.** A write then fails at once whenever another holds the lock.

Check for it:

```go
var e *sqlite.Error
if errors.As(err, &e) && e.Code() == sqlite.BUSY {
	// overload, or another process
}
```

## Without WAL

With `_pragma=journal_mode(delete)`, SQLite's own journal mode (a rollback journal), a writer cannot commit while another connection reads, and a reader cannot read while a writer commits. Inside one process the driver wakes a reader as a writer finishes, and the writer as the last reader finishes, so each waits for the other's work and not for a sleep to end. When the writers still get in first each time, as they can with every core busy, a read that has waited half of `busy_timeout` goes before the next writer. A read can still get `database is locked` when a write transaction, or another process, holds the file for longer than `busy_timeout`. WAL mode, which the driver sets unless the name of the database says otherwise, lets reads go on while one connection writes. The journal mode stays in the database file.

## How much it changes

[benchmarks.md](benchmarks.md#many-writers-at-once) has 64 and 256 goroutines write at once for 30 s with each driver: the slowest write, how many got `database is locked`, on linux and on Windows.
