---
summary: 'How to have each committed change of a table handed to your code with the watcher package: what a change holds, what it guarantees, the options, several processes, Stop and List, dead changes, what to watch out for, and what it costs'
read_when:
  - Keeping a search index, a cache or another service in step with a table
  - Running code after each insert, update or delete of a table, whoever wrote it
  - Asked whether a change can be lost, or come twice, or out of order
  - A migration rebuilt or renamed a watched table, or OnError got ErrChangesLost
  - Changing watcher/ or internal/queuewatch
audience: users
---

# Watch a table for changes

English · [简体中文](watcher.zh-CN.md)

Package `watcher` hands each committed change of a table to a function of your program: each row inserted, updated or deleted, by any writer. Use it to keep a search index, a cache or another service in step with the table, without finding and changing every place that writes it, and without losing a write when the process dies.

To push changes to browsers, keep an index or a cache in step, or send mail when a status changes, see [Show changes live](realtime.md).

A change is written by a trigger, in the same statement as the row. So it is there exactly when the write is: a commit means the change is there, and a write that does not commit leaves none. The changes wait in the database until your handler has run on them, also while no process runs one.

## Use

```go
w, err := watcher.New(ctx, db, "orders")
if err != nil {
	return err
}

// For the life of the program, in a goroutine of its own:
err = w.Run(ctx, func(ctx context.Context, c *watcher.Change) error {
	return reindex(ctx, c) // nil: handled. An error or a panic: again later
}, watcher.OnError(func(err error) { slog.Error("watch orders", "err", err) }))
```

`db` is a database opened with `sqlite.Open("app.db")`, and `"orders"` is a table of it. The package is `github.com/liustack/sqlite/watcher`.

`New` puts triggers on the table and returns once they are in place: every write that commits after it has a change. From then on the table is watched until `Stop`, also across restarts. `Run` hands the changes to your handler, up to 10 at once, until ctx ends. It returns as `queue.Consume` does ([Run Consume with the program](queue.md#run-consume-with-the-program)), and also when the table is no longer watched (below).

## What a change holds

```go
type Change struct {
	ID      int64           // the same each time this change comes: a key to handle it once
	Op      watcher.Op      // watcher.Insert, Update or Delete
	New     json.RawMessage // the row after an INSERT or UPDATE, nil for a DELETE
	Old     json.RawMessage // the row before an UPDATE or DELETE, nil for an INSERT
	At      time.Time       // when the row was written, to the millisecond
	Attempt int             // 1 the first time
	Error   string          // the error of the attempt before
}
```

`New` and `Old` are JSON objects with the columns of the primary key, `{"id":42}`, and the columns you add with `Columns`. Most handlers read the row again by its key, so that they act on the row as it is now.

Values are as SQLite has them, but for two that JSON cannot hold: a BLOB is `{"$blob":"<hex>"}`, and an infinite REAL is `{"$real":"inf"}` or `{"$real":"-inf"}`. `watcher.Values(c.New)` decodes a row into a `map[string]any` with `int64`, `float64`, `string`, `[]byte` and `nil`. To decode into a struct, use `watcher.Blob` and `watcher.Real` for such columns:

```go
var row struct {
	ID    int64
	Photo watcher.Blob // a []byte field would want base64
	Score watcher.Real // a float64 field would refuse {"$real":"inf"}
}
err := json.Unmarshal(c.New, &row)
```

## What it guarantees

- **A committed write has its change, and a write that did not commit has none.** The trigger writes the change in the statement that writes the row, so SQLite commits and rolls back both together: a transaction rolled back, a statement that failed, `ROLLBACK TO`, a crash and a power loss all leave neither.
- **Any writer counts:** this process, another process of the driver, and other programs such as the `sqlite3` shell.
- **At least once.** A change may come twice, as when the process dies after the handler did its work. Use `c.ID` to do the work once.
- **No order.** With several workers, several processes and retries, two changes can come in either order, also two changes of one row. Read the row by its key, or compare `At`.
- **Nothing is dropped while the table is watched.** A change waits however long no `Run` runs. Only a dead change goes, 30 days after it died ([Dead changes](#dead-changes)).

## Options of New

```go
w, err := watcher.New(ctx, db, "orders",
	watcher.On(watcher.Insert, watcher.Update), // these writes only, all three if not given
	watcher.UpdateOf("status"),                 // an UPDATE only when it sets status
	watcher.When("NEW.total > 0"),              // only when this SQL holds
	watcher.Columns("status", "total"),         // carried besides the primary key
)
```

- **`When`** is the `WHEN` of a trigger: it may name `NEW` (in an INSERT or UPDATE) and `OLD` (in an UPDATE or DELETE). With `NEW` in it, leave DELETE out with `On`. It may add nothing of your program: no function, collation or module of virtual tables given to the driver (`sqlite.WithFunction`, `WithAggregate`, `WithWindow`, `WithCollation`, `WithModule`). Another program that writes the table, such as the `sqlite3` shell, has none of them, and its writes would fail. What the table uses already, in a generated column, a CHECK, an index or a trigger of yours, is fine: such a program needs it anyway. `New` fails on an error in it, and changes nothing.
- **`New` with the options the table has writes nothing.** With other options it changes the triggers in one transaction, and the last `New` wins. Give every process the same options, from the same code.
- **The table** must be a table of the main database with a declared primary key. A rowid is no key: `VACUUM` may change it, and a change would name another row. Views, virtual tables and temporary tables are refused.

## Options of Run

| Option | What it does |
| --- | --- |
| `watcher.Workers(n)` | How many changes run at once, each in its own goroutine. 10 if not given. |
| `watcher.MaxAttempts(n)` | How many times a change may come before it is dead. 20 if not given. |
| `watcher.MaxRun(d)` | How long a handler may run before its context is cancelled. 30 minutes if not given. |
| `watcher.OnError(f)` | Gets the errors `Run` goes on after, and `ErrChangesLost`. |

What the handler returns works as in the queue ([What happens to a message](queue.md#what-happens-to-a-message)): `nil` is handled. An error or a panic tries again after n⁴ seconds, at most 24 hours. `watcher.RetryIn(d)` comes again after d, not counted. `watcher.NoRetry(err)` makes the change dead at once.

`Run` checks the triggers of the table as it starts and each minute. It returns:

- `ctx.Err()`, once ctx ended and the handlers had their time.
- `watcher.ErrStopped`, once `Stop` stopped watching the table, in any process.
- An error once the table is gone, or may have been renamed.
- The error of `database/sql`, once the program closed the database.

## Several processes

Any number of processes on the machine can run `Run` on one table, such as two copies of a server during a deploy. Each change goes to one of them at a time. They share the changes, so a table has one handler: two programs that each run `Run` on the table with different handlers take changes from each other. To send a change to two places, do both in the one handler. A process that pushes changes to its own browsers cannot get them all this way: see [Limits](realtime.md#limits).

## Stop, and finding tables you forgot

```go
err := watcher.Stop(ctx, db, "orders")
```

`Stop` drops the triggers in one transaction, so that a write that commits after it has no change, and marks the table as stopping. Then it deletes the changes not handled yet, the dead ones too, and the record of the table last. It is for good: a `Run` that started before it, in any process, returns `watcher.ErrStopped` within a minute and makes no trigger again, also when `New` has watched the table again since. If `Stop` stops part way, as when ctx ends or the process dies, the table stays stopping: `List` shows it, a `Run` of it returns `watcher.ErrStopped`, and `Stop` again, or `New` of the table, deletes the rest. A table that is not watched is left alone.

A watched table keeps its changes until a handler runs on them. If you remove the code that watches a table and forget `Stop`, they pile up. `watcher.List(ctx, db)` lists every watched table with its backlog, and `watcher.Stats(ctx, db, "orders")` gives one:

| Field | What it is |
| --- | --- |
| `Table`, `Since` | The table, and when it was first watched since its last `Stop`. |
| `Waiting`, `Delayed` | Changes that can be handed out now, and those that wait for a retry. |
| `Held` | Changes a handler runs now. |
| `Dead` | Dead changes. |
| `Expired` | Dead changes deleted 30 days after they died, since the table was first watched. |
| `MissedAt` | When the triggers were found gone ([When changes may be lost](#when-changes-may-be-lost)), until a `Run` with `OnError` has told it. The zero time otherwise. |
| `Stopping` | `Stop` dropped the triggers and has not deleted all the changes yet. `Stop` again, or `New`, ends it. |
| `OldestWait` | How long the oldest waiting change has waited. When it grows, no `Run` keeps up. |

## Dead changes

A change whose handler failed `MaxAttempts` times, or returned `NoRetry`, is dead. It no longer comes to the handler, and stays for 30 days:

```go
dead, err := watcher.Dead(ctx, db, "orders", 100)           // the first 100, by ID
more, err := watcher.Dead(ctx, db, "orders", 100, watcher.After(dead[99].ID))
n, err := watcher.Requeue(ctx, db, "orders", dead[0].ID)    // once the handler is fixed
n, err = watcher.DeleteDead(ctx, db, "orders", dead[1].ID)  // not wanted: deletes the change, not the row
```

A dead change that expires is deleted and counted in `Stats().Expired`, and a running `Run` tells `OnError` with an error that is `watcher.ErrChangesLost`. Unlike a queue, a watched table keeps every dead change until it expires, and never makes a change dead because no `Run` took it.

## When changes may be lost

Two things make the package lose changes, and it tells you of both through `OnError`, with an error that is `watcher.ErrChangesLost`. Then build what you keep in step again from the table.

- **The triggers were gone.** A migration that SQLite's `ALTER TABLE` cannot do makes a new table, copies the rows, drops the old one and renames the new one. Dropping the table drops its triggers, so writes after that have no change. The record of the table says it is watched: the next `Run` check, or `New` as the program starts again, makes the triggers again. The record keeps when they were found gone until a `Run` with `OnError` has told it, so the news is not lost when `New` made them, or the process died first. `Stats().MissedAt` shows it meanwhile.
- **Dead changes expired**, 30 days after they died.

A table renamed with `ALTER TABLE ... RENAME TO` takes its triggers with it, which would go on writing its changes under the old name. The package drops them: `New` and `Run` of the old name return an error that says the table may have been renamed. Watch it with `New` under its new name, and `Stop` the old name to remove what is left of it.

## What to watch out for

- **`REPLACE` gives only an Insert.** `REPLACE` and `INSERT OR REPLACE` that hit a row, by the primary key or any unique constraint or unique index, delete it and insert a new one, but SQLite fires no DELETE trigger for that delete. So there is one Insert, with no Update, and no Delete for the row deleted. Handle an Insert as "the row is now this". With `On(watcher.Update)` or `UpdateOf` you get nothing from such writes: use `INSERT ... ON CONFLICT DO UPDATE`, which gives an Update.
- **`New` is the row right after the statement wrote it,** which a later statement of the transaction, or a trigger of yours, may change. A trigger that sets `updated_at` after each UPDATE makes a second change, and the first has the old `updated_at`. Read the row by its key, and leave such columns out with `UpdateOf`.
- **A handler that writes the table makes changes of its own.** Leave them out with `UpdateOf` or `When`, or the handler runs on its own writes.
- **A write of many rows gives as many changes.** An `UPDATE` of a million rows writes a million changes in its transaction. Narrow them with `UpdateOf` and `When`.
- **Integers past 2^53** decoded into a `float64`, or an `any`, lose digits. Decode into an `int64`, or with `watcher.Values`, or with `json.Decoder.UseNumber`.
- **A TEXT that is not valid UTF-8** comes with U+FFFD in place of the bad bytes, as Go's JSON decodes it.
- **A BLOB is twice as long in hex.** With `sqlite.WithLimit` on `LENGTH`, a large BLOB can make the change, and so the write, too long.
- **Other programs that write the table need SQLite 3.38 or later,** for `json_object`. Older ones fail their writes to it.
- **Replacing the whole database,** as a restore of the replica or the backup API does, gives no changes for the rows it brings.
- **With replication,** call `New` after `replica.Start`, which needs the database untouched before it.

## The tables

The changes are messages of a queue named `watcher:<table in lower case>` in the queue's table `_liustack_queue` ([The tables](queue.md#the-tables)). `queue.New` refuses names that start with `watcher:`. The record of each watched table is a row of `_liustack_watch`. The triggers are named `_liustack_watch_<table in hex>_ins`, `_upd` and `_del`. Read them if you like, but change them only through the package.

## What it costs

Each change is one more row written to `_liustack_queue`, with its three indexes, in the transaction of the write: a statement that writes many rows of a watched table writes as many rows again. The database holds each change, about the size of the columns it carries, until its handler has run.

Writes to a watched table are merged by [group commit](group-commit.md) as other writes are. On an Apple M4 with 64 goroutines each inserting one row per call, a table that is not watched took about 620,000 rows a second, and a watched one about 220,000, as each row writes its change too. In the same process, the handler had a change about 0.2 ms after its write committed (median, 0.6 ms at most in 50 writes).
