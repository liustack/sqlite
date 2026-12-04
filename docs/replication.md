---
summary: 'How to keep a copy of a database in S3-compatible storage with the replica package, bring it back on a new machine or to an earlier time, what happens when the machine is lost and what the store costs, what replication changes for the program, and its limits'
read_when:
  - Setting up replication of a database, or restoring one
  - Asked what the replicator guarantees, or what happens while the store is down
  - Asked what a lost machine means for the data, or what replication costs on R2
  - Looking at the data before a bad deploy, replacing the local database, or moving a replicated database to another machine
  - Changing the user-facing behavior of replica
audience: users
---

# Replication

English · [简体中文](replication.zh-CN.md)

The `replica` package keeps a copy of a database in S3-compatible storage (AWS S3, Cloudflare R2, MinIO and the like), a second or so behind the live file, so that a lost machine costs seconds of writes, not the database. It runs inside your program: there is no other process to deploy. The copy is laid out as Litestream lays it out, so `litestream restore` can rebuild it too.

## Start

Open the database as usual, then call `replica.Start` before anything writes to it:

```go
db, err := sqlite.Open("app.db")
if err != nil {
	return err
}
defer db.Close()
if err := replica.Start(ctx, db, replica.Store{URL: url}); err != nil {
	return err
}
```

`sqlite.Open` is the recommended way. A database opened with `database/sql` works the same:

```go
db, err := sql.Open("sqlite", "app.db")
if err != nil {
	return err
}
defer db.Close()
if err := sqlite.OptimizePool(db); err != nil { // optional: the pool of sqlite.Open
	return err
}
if err := replica.Start(ctx, db, replica.Store{URL: url}); err != nil {
	return err
}
```

That is the whole setup: one line more than without replication. The name of the database is only in the line that opens it, and `db.Close()` ends replication. Call `Start` right after opening the database, before migrations and `queue.New`: `Start` fails if a statement of your process wrote to the database file through this driver before it, so that the mistake shows the first time the program runs. That counts every write since the process first opened the file while it was not replicated, through any `*sql.DB`, also one closed since, and also a write after `db.Close` ended replication, by a connection that was still in use: a later `Start` in the same process fails then. `PRAGMA` settings in the DSN, such as `_pragma=user_version(3)`, do not count as writes. A write through another database's connection that attached the file (`ATTACH`) and detached it again is not seen. The check is there to catch the mistake while you develop, not to guard the data: a process keeps the last 1024 files it saw written, and on a file system that does not record when a file was made (some on Linux), a file renamed, or deleted and made again at its path, can be taken for another. What `Start` finds in the database is checked all the same ([a new machine](#a-new-machine)).

`Start` also fails when the store cannot be reached (in the process that uploads: see [several processes](#several-processes-on-one-machine)), for a database not in WAL mode (one opened with `_pragma=journal_mode(delete)`, say: `sqlite.Open` and `sql.Open` choose WAL), and for a database in memory or opened read-only. It fails for a `*sql.DB` whose connector another package wraps (as tracing packages do), as `sqlite.OptimizePool` does.

Write nothing to the database until `Start` returned. A write of your process before it makes it fail. While it restores the replica into a new database, it holds the write lock for about a second per GB: a write of another process waits for it, and fails with `database is locked` if that takes longer than its busy timeout.

`Store.URL` has the form `s3://bucket/path`, one path for each database. Its query parameters accept `endpoint` (default `https://s3.<region>.amazonaws.com`) and `region` (default `AWS_REGION`, or `us-east-1` if unset). R2 uses `region=auto`:

```
s3://my-bucket/app.db?endpoint=https://<account>.r2.cloudflarestorage.com&region=auto
```

Plain `http://` endpoints work on `localhost`, `127.0.0.1` and `::1`, such as a MinIO on your laptop. For a host other than this machine, such as `http://minio:9000` in another container, set `Store.AllowHTTP`. An empty `Store.URL` is an error, not a way to turn replication off: leave out `replica.Start` for that.

By default, credentials come from `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN`. You can set `Store.Credentials` instead, with `replica.StaticCredentials` for fixed keys or your own `CredentialsProvider` (for example, wrapping the AWS SDK's instance role provider). No replicator error, status or event shows the secret or the session token.

Options of `Start` you may want to change:

| Option | Default | What it does |
| --- | --- | --- |
| `replica.SyncInterval(d)` | 1s | How often committed changes are copied into the staging folder. Longer means fewer uploads, and more writes lost with the machine |
| `replica.Retention(d)` | 24h | How far back a restore can go at least. A snapshot of the database is uploaded every `Retention` or once a day, whichever is more often |
| `replica.StagingLimit(n)` | 1 GiB | Staging stops once staged changes not uploaded pass this size (for example, while the store is down) |
| `replica.OnEvent(f)` | none | Gets what replication does on its own (a restore, a full copy) and the errors of its work in the background, as they happen ([health](#health)) |
| `replica.Lease()` | off | One machine at a time writes to the database, the one that holds a lease in the store ([one machine at a time](#one-machine-at-a-time)) |

## A new machine

On a new machine, run the same lines. `sqlite.Open` makes an empty database, and when `Start` finds the database empty and the replica holding one, it restores the latest state of the replica into it before it returns, with every check a restore makes ([below](#restoring-to-a-file)). `replica.OnEvent` gets an `EventRestored` with the TXID, and `Status` counts it in `Restores`.

"Empty" means the database is new, with what the WAL holds: nothing in `sqlite_schema` (no table, index, view or trigger), no page but the first, and no change of the schema ever made in it (its schema cookie, which `PRAGMA schema_version` reads, is 0). A database whose tables were all dropped is not empty: it is a state of its own, and `Start` never restores the replica over it. `user_version` and `application_id` do not count, so a DSN may set them, as each connection opens: the restored database has the replica's. Replacing it loses nothing. SQLite gives the restored database the schema version and change counter of the new one, so its first page differs from the replica's: `Start` uploads that one page as the replica's next state, not the database. A URL whose path has a typo points to an empty replica, and `Start` cannot tell that from a first start: it starts a new replica there. On a new machine, `Status` with `Restores` at 0 means the URL found nothing to restore: check it. A bucket, an endpoint or credentials that are wrong are errors.

Run migrations after `Start` returned, on every machine: a migration that runs first makes tables in the new database, `Start` can no longer restore into it and fails with `replica.ErrDiverged`. The same goes for a migration that another process runs, such as a command that runs before the server starts: open the database the same way and call `replica.Start` first, then migrate and close it, or run it only once the server's `Start` returned.

If the replica's pages are of another size than the new database's (8192 bytes against the default 4096, say), the database is restored with its own page size and uploaded whole as the replica's next state, and `OnEvent` gets an `EventFullCopy` that says why. To keep 8192, open the database with `_pragma=page_size(8192)`.

## What changes for your program

- **Writes never wait for S3.** Commits are copied into a staging folder beside the database (`app.db-replica/`) and uploaded in the background. A slow or down store never slows a write or makes it fail.
- **The database stays in WAL mode, and the replicator runs the checkpoints.** While replication runs, `PRAGMA wal_checkpoint`, setting `wal_autocheckpoint`, any `journal_mode` other than WAL and `locking_mode=EXCLUSIVE` return an error, also on connections that were open before `Start` and in statements prepared before it. The replicator checkpoints every time the WAL grows by 4000 frames (about 16 MB with 4 KiB pages). Once the WAL passes `_wal_limit` (64 MiB by default), the checkpoint waits up to 100 ms for readers so the WAL can start over, just as the driver does without replication ([architecture.md](architecture.md#a-limit-on-the-length-of-the-wal)). Frames still held by a read transaction stay, so a read that never ends lets the WAL grow. Snapshots and full copies read the whole database like any other reader, so the WAL grows by whatever is written while they run. On a large database or a slow disk, it grows by more than 4000 frames.
- **Only this driver in this process is tracked.** If another process (such as the sqlite3 shell or another program) writes and checkpoints the file, the replicator finds that it missed changes, stages a full copy of the database and reports it (`EventFullCopy`). Nothing is lost, but the whole file must be uploaded.
- **A failed sync of the WAL or the database costs a full copy.** Either one stops the WAL, and the replicator learns only that it stopped. When the sync of the WAL failed, the writes cut from it may already have been uploaded. When the sync of the database failed, nothing is cut. Either way, once the WAL works again the replicator stages a full copy of the database and reports it ([architecture.md](architecture.md#when-a-sync-of-the-wal-or-the-database-fails)).
- **One process uploads a database file at a time** ([several processes](#several-processes-on-one-machine)), and one `Start` per file in a process: a second one in the same process fails.
- **A replicated file cannot be attached.** Running `ATTACH` on it fails, whether from another database's connection or its own, in the process that uploads and in those that follow it, because writes through `ATTACH` would go around the replicator. Likewise, `Start` fails while a connection has the file attached.
- **A replicated file has one name.** `Start` fails on a database file with more than one name (hard links): SQLite keeps a WAL for each name, and processes that open two names would each replicate the file.
- **Disk:** the staging folder holds unuploaded changes and the last full copy of the database. Leave room for `StagingLimit`, your largest transaction, a snapshot and your largest merge. Staging stops only after pending data passes `StagingLimit`, so the final staged write (such as a large transaction) can push usage above the limit. Snapshots and merges also use the folder for a while. A snapshot needs one copy of the database. A merge downloads all of its input files (up to 256) before writing the merged output beside them, so a database that rewrites most of its pages every minute may need space for many copies of itself during an hourly merge. A restore on a new machine needs room for one more copy of the database while it runs.
- **CPU:** copying each commit costs a little on the writer's side. [Benchmarks](benchmarks.md#replication) has the numbers.

## How far behind the copy is

When the store is up and nothing is backlogged, the copy is usually `SyncInterval` plus one upload behind the last commit. Files upload one at a time. A merge uploads the files staged between its downloads, but a snapshot holds them until it is uploaded, so the copy can fall further behind after an outage, against a distant store, or while the snapshot of a large database goes up.

If a write must reach the store before you go on, call `replica.Sync`: once it returns without an error, everything committed before the call is in the store. The `Point` it returns names that state, and a restore can go back to it later:

```go
p, err := replica.Sync(ctx, db)
```

A `Point` has a `TXID` and a `Time`. A TXID numbers replica files the same way Litestream does: each copy into staging gets one TXID and holds every commit since the previous copy. Restore points fall at file boundaries, not individual commits.

## Health

`replica.Status` gives a `replica.State`, where replication of a database is: what it does now (`Phase`), the process of this machine that uploads (`Replicator`), the newest state in the replica, how long the oldest commit not in the replica yet has waited, the bytes waiting, what keeps the replica behind, and the restores and full copies since `Start`. For a health check:

```go
s, err := replica.Status(db)
if err != nil || s.Err != nil || s.Lag > time.Minute {
	w.WriteHeader(http.StatusServiceUnavailable)
}
```

`s.Err` is nil when nothing keeps the replica behind. It is the error of the last upload, an error matching `replica.ErrStagingFull` while staging is stopped, one matching `replica.ErrConflict` once uploads stopped for good (`Phase` is then `replica.PhaseStopped`), or the error of the last copy into the staging folder that failed, such as a folder that cannot be written, until one goes through. `sqlite.Stats()` reports the same numbers in `Replica`, for a status page with everything ([stats.md](stats.md)).

The package prints nothing and logs nothing. What replication does on its own goes to `replica.OnEvent`, if you give it, as it happens: a restore (`EventRestored`), a full copy and why (`EventFullCopy`), a failed upload (`EventUploadFailed`, the first and then at most one a minute) and the uploads that go through again (`EventUploadsResumed`), staging stopped (`EventStagingFull`), another replicator (`EventConflict`), a takeover from another process (`EventTookOver`), a takeover that failed (`EventTakeoverFailed`, the first and then at most one a minute), and with `Lease`, the waits for the lease, its taking, its loss and its renewal after a loss ([one machine at a time](#one-machine-at-a-time)). `OnEvent` runs in a goroutine of its own, one event at a time, with no lock of the replication held, so it may call `Sync` or `Status`. While it has not returned, only the latest event of each kind waits for it, and `db.Close` returns once it got those that wait. An `Event` logs as a group with `log/slog`, so a program that wants a log line writes one line:

```go
replica.Start(ctx, db, store, replica.OnEvent(func(e replica.Event) {
	slog.Info("replica", "event", e)
}))
```

The function runs on a goroutine of the replicator, or in `Start` and `db.Close`: it should return soon, and must not call `db.Close` or wait for a write. The errors `Start`, `Sync` and `db.Close` return carry their facts in fields, for `errors.As`: `*replica.DivergedError`, `*replica.OtherReplicaError` and `*replica.CloseError`.

## Shutting down

`db.Close()` ends replication: it stages what is left, checkpoints, and uploads, all within 10 seconds. Stop taking requests first, so that the last writes are in:

```go
srv.Shutdown(ctx) // stop taking requests first
db.Close()        // replication ends with it, uploading what is left
```

What could not be uploaded in time stays staged, and the error of `db.Close` says how many bytes. The next `Start` uploads them first. If staging was stopped at `StagingLimit`, `db.Close` uploads the staged files first, then stages a full copy covering later commits and uploads it within the same 10 seconds. If the store is still down, the error matches `replica.ErrStagingFull`, and the next `Start` stages and uploads that full copy. Connections still in use when `db.Close` runs keep working: what they commit after it stays in the local database, and the next `Start` replicates it.

Closing another `*sql.DB` of the same file does not end replication: only the one `Start` was given does.

## When the machine is lost

A single failed disk is handled by the RAID or replicated volume under your VPS. This replica covers the rarer case where the whole machine and its disks are lost: a new machine restores the database with every commit up to about the last second. Any commits from that final second are the ones not uploaded yet.

Measured with `TestLostOnKill` ([bench/README.md](../bench/README.md)): a process replicates to Cloudflare R2 with default settings while goroutines insert rows, then gets SIGKILL so uploads stop immediately, just as when a machine is lost. The replica is restored on the same machine and compared against every write the process had acknowledged. Setup: Apple M4, home internet to R2, 10 s of writes before each kill:

| Writes a second | Kills | Acknowledged writes missing | Newest write in the replica, before the kill | Restore |
| --: | --: | --: | --: | --: |
| 100 | 5 | 84 to 94, and 290 once | 0.86 to 0.95 s, and 2.9 s once | 4.0 to 5.6 s |
| 1,000 | 5 | 867 to 951 | 0.87 to 0.95 s | 6.7 to 7.3 s |

The single longer gap came from one slow upload. The one-second window holds only while uploads keep up with writes: at 1,000 small rows a second, the WAL grows by about 0.1 MB/s. At full speed across 64 goroutines (250,000 to 330,000 rows a second, 30 to 40 MB/s), the home connection fell behind, 300 to 390 MB was still waiting at SIGKILL, and nearly all 10 s of writes were lost. A VPS has more bandwidth to its store than a home connection, but the store still needs to keep up with the write rate.

For comparison, managed Postgres in its default setup:

- **Amazon RDS in one Availability Zone** uploads its transaction log every 5 minutes, so losing the instance typically loses up to 5 minutes of writes. Recovery is started by hand and takes from about 10 minutes to hours ([AWS](https://aws.amazon.com/blogs/database/amazon-rds-under-the-hood-single-az-instance-recovery)).
- **Supabase** backs up once a day unless you pay for point-in-time recovery, whose worst case is 2 minutes ([Supabase](https://supabase.com/docs/guides/platform/backups)).
- **A synchronous standby** (RDS Multi-AZ) requires a second instance and slows commits, and still loses commits when replication falls back to asynchronous or a wait is cut short ([MySQL](https://dev.mysql.com/doc/refman/8.4/en/replication-semisync.html), [PostgreSQL](https://postgresql.org/message-id/FDE157D7-3F35-450D-B927-7EC2F82DB1D6%40amazon.com)).

When a write must not be lost even then, call `replica.Sync` before you answer the request: once it returns without an error, the write is in the store.

### What it costs on R2

An active database uploads about one file a second while writes happen and nothing while idle, plus one merge per minute and one per hour. R2 counts each upload as a Class A operation: 1 million a month are free, then $4.50 per million, with free downloads ([R2 pricing](https://developers.cloudflare.com/r2/pricing)). A database written to every second of a 30-day month makes about 2.6 million uploads, costing about $7. A database written to for fewer than about 11 days' worth of seconds stays in the free tier. `replica.SyncInterval(3 * time.Second)` also keeps any database in the free tier, making the window about 3 s.

## While the store is down

Writes go on as usual and changes pile up in the staging folder. Any request that fails with a temporary error (no response, 5xx or 429) is tried again up to twice within a second or two, so an occasional dropped connection or brief 503 does not fail the job. After that, the job tries again with longer waits after each failure, up to a minute apart. `OnEvent` gets `EventUploadFailed` at the first failure and at most once a minute after, and `EventUploadsResumed` once uploads go through again.

Once staged changes pass `StagingLimit`, staging stops, `OnEvent` gets `EventStagingFull`, and `Status.Err` matches `replica.ErrStagingFull`. Checkpoints still run, so the WAL does not grow because the store is down. When the store comes back and the staged files finish uploading, the replicator uploads a full copy of the database and goes on staging from there. Changes written while staging was stopped do not have their own restore points. If the machine is lost while the store is down, any unuploaded changes are lost with it: no design can keep them while the store cannot be reached.

## Looking at an earlier state

The database only goes forward: no earlier state ever becomes the replica's state again. To see how the data was before a bad deploy, or to take some of it back, copy that state into a file of its own:

```go
p, err := replica.RestoreFile(ctx, "before.db", store, replica.At(t))
```

`replica.At(t)` picks the state just before `t`. A `Point` that `Sync` returned picks one exactly: `replica.AtTXID(p.TXID)`. Read the copy with any SQLite tool, and write what you want back to the database as new writes, through the program. `Start` on the copy fails with `replica.ErrDiverged`, unless it is the latest state.

## Moving to another machine

Stop the program on the old machine first: its `db.Close` uploads the last writes. Then start the program on the new machine with no database there: `Start` restores the replica into it, as on [a new machine](#a-new-machine).

If the old program still runs when the new one starts, one of them is refused on its next upload and stops uploading with `replica.ErrConflict` ([limits](#one-replicator-per-replica)). Its writes stay in its local database. With `replica.Lease()`, the new program waits in `Start` until the old one stopped or has not renewed the lease for 30 seconds ([one machine at a time](#one-machine-at-a-time)).

## Checking that the backup restores

A backup never restored is not known to be one. `replica.Verify` restores the replica into a temporary file, with every check a restore makes, and removes it:

```go
p, err := replica.Verify(ctx, store)
```

It only reads the replica, so it can run anywhere, at any time, beside the program. It needs room for one copy of the database in `os.TempDir()`. Run it now and then, from a job of its own.

## Restoring to a file

`replica.RestoreFile(ctx, "copy.db", store)` rebuilds a database from the replica as a new file: the latest state, or the one `replica.At` or `replica.AtTXID` picks. It downloads the newest snapshot that fits and every file after it. It checks each file's own checksum, the database's checksum after applying it, and the database's checksum before applying it when it starts where the previous file ended. It then runs `PRAGMA integrity_check` on the result, and puts the file in place only after every check passes. It never writes over a file, nor beside a WAL or journal that is there, and leaves nothing beside the file. The program does not need it: `Start` restores the latest state into a new database itself.

## Replacing the local database

When the database and the replica went apart, `Start` fails with `replica.ErrDiverged` and an error that says where each is and what to do. It happens on a new machine where something wrote to the database before `Start` (a migration, a test, another process), after a database was imported, repaired or copied in by hand, and when another machine wrote to the replica. The replica holds the data that counts: stop every process that has the database open, and remove the local database:

```go
movedTo, err := replica.RemoveLocal(ctx, "app.db", store)
```

It holds the database locked from start to end, so no process reads or writes it meanwhile. It uploads the staged files that go on from the end of the replica, restores the replica with every check a restore makes, and compares it with the database page by page. Only when they are the same does it remove the database, its `-wal`, `-shm` and `-replica`. It never stages anything itself. Otherwise (the database went apart from the replica, its last commits were never staged, the replica does not restore, or the store cannot be reached), it moves them into a new folder beside the database, `app.db.removed-<time>`, and returns its path: nothing is ever lost. Before it removes or moves anything, it writes the name of that folder in `app.db.removing` and moves every commit from the WAL into the database file. From then on until it ends, no process of the driver opens the database: `sqlite.Open` fails and says to run `RemoveLocal` again. A connection that opened the file a moment before, while `RemoveLocal` checked the replica, waits for the lock, and once the files are removed or moved, a write it tries fails with a disk I/O error: nothing it writes commits. So nothing writes to the database between the check and the removal, and when the removal or the move stops half way, as when the process is killed, no program makes a new database at the path. The next `RemoveLocal` goes on into the same folder. It fails while a process has the database open or replicates it, and follows a symbolic link to the database it names. Then start the program as usual, with `Start` called before anything writes to the database, migrations too, also those another process runs: `Start` restores the latest state of the replica.

## Several processes on one machine

Call `Start` in every process that opens the database, right after opening it: the server, and the commands beside it, such as a migration run before the server starts, or a cron job. One process uploads at a time, the one that holds the lock of the staging folder (`app.db-replica/lock`). The kernel lets the lock go when that process ends, also when it is killed.

- **The process that gets the lock** does what this page says: it checks the replica, restores it into a new database, and uploads. It writes how it stands into `app.db-replica/state` for the other processes. While it starts it also holds `app.db-replica/start`, and once it is ready it holds `app.db-replica/ready` until it lets the lock go, so that the others never take a state file left by an earlier process for its own, also when a process that starts fails or is killed.
- **A process that does not get it** makes no request to the store and reads no credentials, in `Start`, as it writes and in `db.Close`. `Start` checks that the process that holds the lock replicates to the same bucket and path (else it fails with `replica.ErrOtherReplica`, naming that process and both URLs), waits until that process is ready (on a new machine, until it restored the replica), and returns. Its connections then run no checkpoint and refuse the PRAGMAs that would, so its writes stay in the WAL and the other process uploads them with its own. It takes the lock in the background once it is free, and from then on it uploads, going on from the staging folder: no full copy. Before its first upload it checks that the replica ends where the staged files go on from: when another machine wrote to it meanwhile, it uploads nothing and stops with `replica.ErrConflict`, keeping the lock. When the store cannot be reached then, it stages and checkpoints as usual and catches up later. When it cannot take over, it tries again later, and `Status.Err` and `OnEvent` (`EventTakeoverFailed`) say why. `Start` checks there what it can without a request, such as an `http://` endpoint on another host without `AllowHTTP`, so that such a setting fails at once, not at the takeover.
- **`Status` there** reads only the state file: it gives the other process's numbers, `Phase` is `replica.PhaseFollowing` and `Replicator` is its pid. `Sync` there fails at once with `replica.ErrNotReplicator`: call it in the process that replicates, the one `Replicator` names.
- **No connection of this driver checkpoints a file another process replicates**, in any process: not the driver's own checkpoints, not `PRAGMA wal_checkpoint` (which returns busy), not a checkpoint through an attached database, and not the one SQLite runs as the last connection of the database closes: while any process holds the lock, the replicator's own process too, that connection leaves the WAL as it is, and the replicator stages it later. So a process that never calls `Start` writes the same way while another process holds the lock, with no checkpoint, also on connections it opened before. While no one holds the lock, it checkpoints as usual, and the next process to replicate uploads a full copy: nothing is lost.
- **A cron job or a migration that starts while the server runs** follows it. When the server stops first (a deploy), the job takes over and uploads until its `db.Close`, then the new server takes over. With `Start` in the job too, a new machine needs no order: whichever process starts first restores the replica, and the others wait for it.

The sqlite3 shell and other programs are not covered: their frames are uploaded with the others, and a checkpoint of theirs costs a full copy.

## One machine at a time

Without an option, a replica must have one machine writing to it, and your deploys see to it: stop the old machine before the new one starts ([moving](#moving-to-another-machine)). With `replica.Lease()`, the replicator sees to it, for a database whose second writer must never happen, not even for seconds:

```go
if err := replica.Start(ctx, db, store, replica.Lease()); err != nil {
	return err
}
```

**What it guarantees.**

- **One machine writes.** The process that uploads holds a lease in the store, `<path>/lock.json`, and renews it every 10 seconds. While another machine holds the lease, `Start` waits, and the program serves nothing: `Start` has not returned. It takes the lease once the holder released it, which `db.Close` does once it uploaded the last writes, or once it saw the lease unchanged for 30 seconds.
- **A machine that cannot renew stops writing first.** 25 seconds after it sent the last renewal that went through, every write to the database fails with `replica.ErrLeaseLost` (a `*replica.LeaseLostError`, with how long ago the last renewal went), until a renewal goes through again. Reads go on. The write is refused before it commits: as it starts, or at the `COMMIT` of a transaction that began before, which SQLite then rolls back, so the program gets an error for it. A batch of [group commit](group-commit.md) is refused whole. Both machines measure time on their own clock only, never by comparing the two, so the holder stops before the other machine takes over as long as their clocks run at about the same rate (within 5 seconds in 30). The clock keeps counting while the machine sleeps. The deadline is kept with the boot of the machine and, on Linux, its time namespace: a deadline of another boot or another time namespace counts as passed, so processes in two time namespaces that share the database refuse writes.
- **An old holder never writes into the replica after the takeover.** Before `Start` returns, the new holder uploads a file as the next TXID of the replica (page 1 alone when it has nothing else to upload, which changes nothing). An old holder that comes back from a freeze meets that TXID taken at its next upload: it stops uploading, merging and deleting, refuses every write for good, and `Status.Err` matches `replica.ErrConflict`. Start the program again to wait for the lease. That file is never deleted, so an upload of the old holder held up for any time, in its network or in a frozen process, still meets it: a marker, `<path>/fence/<TXID>`, says so to every later holder. A machine past its deadline never starts a merge, a snapshot or a delete.
- **Every process of the machine follows it.** Processes that follow the one that uploads ([several processes](#several-processes-on-one-machine)) refuse writes the same way: they read the deadline in `app.db-replica/lease`. So do processes of the driver that never call `Start`: each connection reads the lease file as it opens, also when no process holds the lease. So between the stop of the old server and the start of the new one, a cron job's write fails with `ErrLeaseLost`: no process of the machine holds the lease then. Try it again later. For the same reason, a write after `db.Close`, by a connection still in use, fails: the lease is released. The lease file has the permissions of the database, and a process that cannot read it refuses its writes. Every process should call `Start` with the same options: one with `Lease` beside one without fails `Start`.

**What it cannot cover.**

- **Writes not uploaded yet.** Replication stays asynchronous. A write that went through before the deadline, and was not uploaded when another machine took over, is not in the replica: the new holder goes on from the replica's end, and the write stays in the old machine's local database only. Call `replica.Sync` before you answer a request whose write must be in the replica.
- **A write that stalls in its commit.** The deadline is checked as the write starts and at its `COMMIT`, just before SQLite writes the commit to the WAL. A process that stalls right after that check, past the deadline, still commits on the old machine when it resumes, after the takeover. A virtual machine that its host pauses, with a clock that does not run during the pause, may likewise take a few writes when it resumes, before it reads its clock past its deadline. Such writes never reach the replica: the old machine's next upload meets the TXID the new holder took, and it refuses writes from then on. They stay in the old machine's local database only.
- **A connection opened before the lease.** A process that never calls `Start` and opened a connection before the lease file was made learns of the lease when it opens a new connection, or at its next automatic checkpoint, at most 1000 frames of WAL later. Until then that connection's writes are not refused. Call `Start` in every process.
- **Litestream compares wall clocks.** `lock.json` has the format of Litestream's lease, and Litestream takes a lease whose `expires_at` has passed by its own clock. So a Litestream that takes a lease of the same path keeps out this replicator, and this one keeps out Litestream, only while the clocks of both machines are set right.
- **Requests your program serves.** Lease does not split them between machines: a machine that is not ready (its `Start` has not returned) must not serve.

**Deploys: stop, then start.** A deploy that stops the old version before it starts the new one works as is: systemd restarting a service, `docker compose up`, Kubernetes with `strategy: Recreate` or a StatefulSet. The old process's `db.Close` uploads the last writes and releases the lease, and the new `Start` takes it at once. A deploy that starts the new version first and stops the old one once the new one reports ready (Kubernetes `RollingUpdate` with `maxUnavailable: 0`, Docker Swarm with `order: start-first`, Kamal) never gets there when the new version reports ready only once `Start` returned, through a readiness probe or a health check: the new `Start` waits for the lease the old process holds, and the old one is not stopped. Kubernetes then reports `ProgressDeadlineExceeded` after `progressDeadlineSeconds` (600 by default), rolls nothing back and keeps trying, while the old pods go on serving. Kamal fails the deploy after `deploy_timeout` (30 seconds by default) and stops the new container. With no readiness probe, Kubernetes takes the new pod for ready and stops the old one: the lease then goes over as with stop then start, but the new pod takes requests before its `Start` returned. Choose stop then start with Lease.

**What it costs.**

- **Requests.** One PUT every 10 seconds for each database, about 260,000 a month. On R2 that is a quarter of the free million Class A requests, and about $1.20 a month past them. A machine that waits sends a HEAD every 2 seconds, during deploys only. Each takeover adds a marker and keeps the level 0 file it names, a page or so, for good.
- **Waiting after a crash.** A machine that died without releasing the lease is taken over after about 32 seconds. After `db.Close`, at once.
- **Writes stop while the store is down.** 25 seconds after the last renewal, writes fail until the store answers again. Without Lease, writes go on while the store is down.
- **A store with If-Match.** `Start` checks that the store writes over `lock.json` only with its ETag (`If-Match`), and that it gives the ETag of each write, and fails with `replica.ErrNoConditionalWrites` if not. AWS S3, R2 and MinIO do. `Lease` with `SingleWriter` fails.

`Status` tells where the lease is, also while `Start` waits, and so does `sqlite.Stats()`: `Phase` is `replica.PhaseWaitingLease`, and `Lease` has the holder (`host:pid:` and a nonce of each taking of the lease, as `lock.json` says), its generation, how long ago this machine saw it renewed, and whether writes are refused. A health page can say so:

```go
s, _ := replica.Status(db)
if s.Phase == replica.PhaseWaitingLease {
	fmt.Fprintf(w, "waiting for the lease of %s, renewed %s ago", s.Lease.Holder, s.Lease.Renewed)
}
```

When its context ends first, `Start` fails with a `*replica.LeaseHeldError` (the holder, the generation and how long ago it was renewed), which matches `replica.ErrConflict`. `OnEvent` gets `EventLeaseWait` as `Start` starts to wait and every 30 seconds after, `EventLeaseTaken`, `EventLeaseLost` when writes stop, and `EventLeaseRenewed` when they go on again.

## Several databases

One `Start` for each file, each with a path of its own: here `urlOf` gives one, such as `s3://my-bucket/events.db` for `events.db`.

```go
for _, name := range []string{"app.db", "events.db"} {
	db, err := sqlite.Open(name)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := replica.Start(ctx, db, replica.Store{URL: urlOf(name)}); err != nil {
		return err
	}
}
```

Each replicator has its own goroutines, staging folder and connection to the store. After a machine is lost, each file is restored on its own, so the files can be up to a second apart.

## Limits

### One replicator per replica

A replica must have one process writing to it.

- **On one machine, this is enforced per database file.** The process that holds the lock of the staging folder uploads, and the others follow it ([several processes](#several-processes-on-one-machine)). It does not stop two different files, such as a copy of the database, from replicating to the same URL.
- **Across machines, `replica.Lease()` sees to it** ([one machine at a time](#one-machine-at-a-time)). Without it, your program must, and what follows is what the replicator catches.
- **What the replicator catches.** Every file uploads only if its key does not exist yet, so a second replicator from the same history is refused on its first upload and stops with `replica.ErrConflict`. Before uploading, if it has not checked for 5 minutes, the replicator also checks that the replica still ends where it left it. Together, these catch a second replicator during normal running and after one of them lost access to the store.
- **What it can miss.** Some races can slip past these checks, such as an old machine that still runs while a new one takes over, and whose files the new one merged and deleted at the wrong moment. Two histories can then end up in the replica. Because a restore checks every checksum, it never builds a mix of the two, but it may fail or bring back the old machine's history.
- **When moving a database to another machine:** stop the old program before the new one starts ([above](#moving-to-another-machine)).

`Start` checks that the store refuses a second write to the same key (`If-None-Match`). If the store does not, `Start` fails with `replica.ErrNoConditionalWrites` unless the option `replica.SingleWriter()` says your program makes sure only one process replicates.

### Restoring to a time

`At` picks files by the times in their headers, taken from the clock of the machine that staged them. A restore checks the first skipped file in each level and trusts the times of later files, as `litestream restore` does. If that clock moved backward, restoring to a time may give a state slightly before or after the time asked. Restoring by TXID or to the latest state ignores times.

### Telling two databases apart

To tell whether the database is where the replica or the staged files end, `Start` compares one checksum of the whole database: the LTX checksum, which XORs a CRC-64 of each page with its number, as Litestream does. Two databases that differ only by two pages swapped have the same one, so a database copied in by hand that is exactly such a swap of the replica's state would be taken for it. `RemoveLocal`, which removes data, compares every page instead.

### What is left out

- No client-side encryption: it would make the replica unreadable by `litestream restore`. Data goes over HTTPS, and the bucket's own encryption at rest applies.
- No read replicas, no other kind of storage, no command line tool.
- Replication is asynchronous: a commit returns before it reaches the store.

## What the store holds

The replica at `s3://bucket/path` stores LTX files under `path/`: level 0 holds one file per copy into staging, level 1 merges new level 0 files every minute, level 2 merges level 1 files every hour, and level 9 holds snapshots. Level 0 files are deleted 30 minutes after a level 1 file takes them in. After that, single TXIDs inside that level 1 file can no longer be restored. Restoring to a time inside that range gives the state at the end of the last file made before that time: usually up to a minute earlier, or more after an outage when one merge takes in everything staged during the outage. The replica keeps the newest snapshot taken before the `Retention` cutoff, plus every snapshot after it, and deletes older snapshots and the files only they needed.

An idle database makes no requests once this work finishes. An active database uploads one file every `SyncInterval`, one whenever the WAL grows by 4000 frames, and one for each `Sync` call, plus the merges.

`litestream restore` v0.5.18 rebuilds the exact same database at every point the replica can still restore, both by TXID and by any time both tools accept. Tests check this ([testing.md](testing.md#the-s3-client-and-the-replica)).

## Stores

The replicator is tested against MinIO. AWS S3 and Cloudflare R2 support the conditional writes it needs. Any store that speaks the S3 API, uses SigV4 signing and supports `If-None-Match: *` on PUT and multipart upload completion works the same way. `replica.Lease()` also needs `If-Match` on PUT, which AWS S3, R2 and MinIO support. For a store without conditional writes, pass `replica.SingleWriter()` and make sure on your own that only one process replicates.
