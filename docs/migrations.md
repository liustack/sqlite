---
summary: 'Which schema changes and backfills are instant, which hold the write lock as long as they run, and how to run each without database is locked errors'
read_when:
  - Changing the schema of a database a server is using (ALTER TABLE, CREATE INDEX, rebuilding a table)
  - Backfilling a column or deleting many rows
  - Asked whether a migration stops the app or fails its writes
  - Running a migration tool (goose, golang-migrate) against a SQLite file
audience: users
---

# Migrations without locked errors

English · [简体中文](migrations.zh-CN.md)

SQLite lets one connection write a database file at a time, and it has no row locks. A write transaction that runs for a minute makes every other writer wait for that minute, and a writer that waits longer than `busy_timeout` (5 s by default) fails with `database is locked`. SQLite has no `CREATE INDEX CONCURRENTLY`, and `BEGIN CONCURRENT` is only in a branch of SQLite, not in a release. So a slow migration cannot be made invisible. What you can do is know which ones are slow, and run those where no writer waits for them. Reads go on during all of it, as the file is in WAL mode: a loop of reads that ran beside a rewrite of a 100 MiB table and the build of an index on it did not wait for either (102,880 reads, the slowest 0.55 ms).

## Which migrations are slow

| Migration | How long it holds the write lock | What to do |
| --- | --- | --- |
| `CREATE TABLE`, `CREATE VIEW`, `ALTER TABLE ... RENAME TO`, `RENAME COLUMN` | A moment, whatever the size of the table | Run it any time |
| `ADD COLUMN` | A moment, whatever the size of the table, unless the new column has a `CHECK` or is a generated column that is `NOT NULL` | Run it any time. With a `CHECK` or a `NOT NULL` generated column, treat it as a rebuild |
| `DROP INDEX`, `DROP TABLE` | Short, and it grows with the size, as pages are given back to the file: 12 to 60 ms for a table of 2 million rows | Run it any time, and time it first on a very large table |
| `DROP COLUMN` | As long as it takes to rewrite the table: 0.6 s for 2 million rows | [Run it before serving](#rebuilds-and-big-index-builds) |
| Rebuild of a table (change a type, add a constraint, reorder columns) | As long as it takes to copy the table | [Run it before serving](#rebuilds-and-big-index-builds) |
| `CREATE INDEX` on a big table | As long as it takes to read the table and sort the index: 0.5 to 1.2 s for 2 million rows | [Run it before serving](#rebuilds-and-big-index-builds) |
| `UPDATE` or `DELETE` of many rows | As long as it runs, if it is one statement | [Split it](#backfills) |

The times are from one run of the driver on a Mac, on rows of a number and a 40 character string. They show the shape, not what your disk gives. A table ten times larger takes about ten times as long.

The first two rows are what SQLite says in [its ALTER TABLE page](https://www.sqlite.org/lang_altertable.html): `ADD COLUMN` and the renames only change the SQL text of the schema, so they run as fast on a table of 10 million rows as on one of 1. `ADD COLUMN` still refuses a `PRIMARY KEY` or `UNIQUE` column, a `NOT NULL` column with no default, and a default that is not a constant.

## Backfills

A backfill that is one `UPDATE` or `DELETE` of millions of rows is one transaction, and holds the write lock to its end. Cut it in pieces of about 1000 rows, each its own statement, and loop until one changes nothing. The write lock then changes hands between the pieces, and the writers of the rest of the program go in between:

```go
// backfill fills price_cents, a column added with ADD COLUMN, 1000 rows at a time.
func backfill(ctx context.Context, db *sql.DB) error {
	for {
		res, err := db.ExecContext(ctx, `UPDATE items SET price_cents = CAST(price * 100 AS INTEGER)
			WHERE id IN (SELECT id FROM items WHERE price_cents IS NULL LIMIT 1000)`)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
	}
}
```

Run it with the database from `sqlite.Open("app.db")`, in a goroutine of the program or at start. The pieces are plain `Exec` calls, so they queue with the other writes of the program in order, and the driver may commit them together with those ([group commit](group-commit.md)).

Two things to keep:

- **The `WHERE` must find the rows left cheaply.** Here it is the rows that still have `NULL`. When no index finds them, each piece scans the table from the start, and the loop gets slower as it goes. Then step through the table by key instead (`WHERE id > ? ORDER BY id LIMIT 1000`, and the last `id` of a piece is the start of the next).
- **A piece is its own commit.** If the program stops in the middle, the rows done stay done, and the loop picks up the rest on the next run. Write it so that running it again is harmless, as this one is.

## Rebuilds and big index builds

`DROP COLUMN`, the rebuild of a table, a `CREATE INDEX` on a big table and an `ADD COLUMN` with a `CHECK` cannot be cut in pieces. Each holds the write lock until it is done, so run it where nothing waits:

- **As the program starts, before it serves requests.** Run the migration in `main`, on the same `*sql.DB`, and only then start the server. No other writer exists yet, so none waits. This is the safest place, and what migration at deploy time comes to.
- **In a maintenance window,** with the writers stopped.
- **Not from another process while the server runs.** A migration in the `sqlite3` shell, a cron job or a second copy of your program is another process: it has only SQLite's own locks, and the server's writes wait for it up to `busy_timeout` and then fail ([database-is-locked.md](database-is-locked.md#when-it-can-still-come)). The same holds for a rolling deploy where the new process migrates while the old one still serves: stop the old one first. If the other process must run, start the server with a `busy_timeout` longer than the migration (`_pragma=busy_timeout(120000)`), so its writes wait for it and do not fail. They are still slow for that long.

Time it first, on a copy. `VACUUM INTO` writes a consistent copy of the database without stopping the program:

```sql
VACUUM INTO '/tmp/app-copy.db'
```

Run the migration on the copy, and you know how long the real one holds the lock. Timing on a copy gives the order of magnitude, not the exact time.

Tools such as goose and golang-migrate run each file in a transaction. That is right for the migration, but not for turning foreign keys off, as the next section shows.

### Rebuilding a table

SQLite's way to change what `ALTER TABLE` cannot ([the 12 steps](https://www.sqlite.org/lang_altertable.html#otheralter)) is to create the new table, copy the rows, drop the old table, rename the new one and rebuild its indexes, all in one transaction. It starts with `PRAGMA foreign_keys=OFF`, which does nothing inside a transaction. If foreign keys are on (`_pragma=foreign_keys(1)`), dropping the old table deletes, without an error, every row of the tables that refer to it with `ON DELETE CASCADE`.

So turn them off on a connection of its own, before `BEGIN`, check them before `COMMIT`, and throw that connection away at the end:

```go
// rebuildUsers changes users.age from TEXT to INTEGER, as SQLite's
// ALTER TABLE page describes.
func rebuildUsers(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	// Returning driver.ErrBadConn closes conn and takes it out of the pool.
	defer conn.Raw(func(any) error { return driver.ErrBadConn })
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`CREATE TABLE users_new (id INTEGER PRIMARY KEY, name TEXT NOT NULL, age INTEGER)`,
		`INSERT INTO users_new SELECT id, name, CAST(age AS INTEGER) FROM users`,
		`DROP TABLE users`,
		`ALTER TABLE users_new RENAME TO users`,
		`CREATE INDEX users_name ON users (name)`,
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	broken := rows.Next()
	if err := rows.Close(); err != nil {
		return err
	}
	if broken {
		return errors.New("the rebuild broke a foreign key")
	}
	return tx.Commit()
}
```

Why the connection is thrown away: a connection that ran a `PRAGMA` that sets something is no longer one the driver merges writes on ([group-commit.md](group-commit.md)), and it would go back to the pool with foreign keys off. Closing it at the end gives the pool a fresh connection with your settings. The same code is in the [package documentation](../sqlite.go) of the driver.

The same page of SQLite lists the order of the steps and what to rebuild afterwards: the indexes, triggers and views of the old table. Read them off `SELECT type, sql FROM sqlite_schema WHERE tbl_name = 'users'` before you drop it.

## The WAL and the replica

A migration that runs as one transaction writes every page it changes to the `-wal` file before the database gets them, so the WAL grows with what the migration rewrites. An `UPDATE` of every row of a 100 MiB table left a WAL of 110 MiB. The driver starts the WAL over after the commit, but the file keeps its size until `journal_size_limit` cuts it ([wal-growth.md](wal-growth.md)). Leave room on the disk for the table and its copy at once, since a rebuild holds both until it commits.

A database that is [replicated](replication.md) sends each page that changed to the store. A rebuild of a 5 GiB table is then an upload of about 5 GiB, and its staging folder needs that room too (`StagingLimit` stops staging once the files waiting pass it, but the one transaction that crosses the limit is staged whole). Backfills in small pieces send the same pages over a longer time.
