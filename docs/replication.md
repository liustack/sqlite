---
summary: 'How to keep a copy of a database in S3-compatible storage with the replica package, bring it back on a new machine or to an earlier time, what happens when the machine is lost and what the store costs, what replication changes for the program, and its limits'
read_when:
  - Setting up replication of a database, or restoring one
  - Asked what the replicator guarantees, or what happens while the store is down
  - Asked what a lost machine means for the data, or what replication costs on R2
  - Rolling back after a bad deploy, or moving a replicated database to another machine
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

That is the whole setup: one line more than without replication. The name of the database is only in the line that opens it, and `db.Close()` ends replication. Call `Start` right after opening the database, before migrations and `queue.New`: `Start` fails if a statement of your process wrote to the database file through this driver before it, so that the mistake shows the first time the program runs. That counts every write since the process first opened the file while it was not replicated, through any `*sql.DB`, also one closed since, and also a write after `db.Close` ended replication, by a connection that was still in use: a later `Start` in the same process fails then. `PRAGMA` settings in the DSN, such as `_pragma=user_version(3)`, do not count as writes. A write through another database's connection that attached the file (`ATTACH`) and detached it again is not seen.

`Start` also fails when the store cannot be reached, when another process replicates the same file, for a database not in WAL mode (one opened with `_pragma=journal_mode(delete)`, say: `sqlite.Open` and `sql.Open` choose WAL), and for a database in memory or opened read-only. It fails for a `*sql.DB` whose connector another package wraps (as tracing packages do), as `sqlite.OptimizePool` does.

Write nothing to the database until `Start` returned. A write of your process before it makes it fail. While it restores the replica into a new database, it holds the write lock for about a second per GB: a write of another process waits for it, and fails with `database is locked` if that takes longer than its busy timeout.

`Store.URL` has the form `s3://bucket/path`, one path for each database. Its query parameters accept `endpoint` (default `https://s3.<region>.amazonaws.com`) and `region` (default `AWS_REGION`, or `us-east-1` if unset). R2 uses `region=auto`:

```
s3://my-bucket/app.db?endpoint=https://<account>.r2.cloudflarestorage.com&region=auto
```

Plain `http://` endpoints work on `localhost`, `127.0.0.1` and `::1`, such as a MinIO on your laptop. For a host other than this machine, such as `http://minio:9000` in another container, set `Store.AllowHTTP`. An empty `Store.URL` is an error, not a way to turn replication off: leave out `replica.Start` for that.

By default, credentials come from `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN`. You can set `Store.Credentials` instead, with `replica.StaticCredentials` for fixed keys or your own `CredentialsProvider` (for example, wrapping the AWS SDK's instance role provider). No replicator error, status or log line shows the secret or the session token.

Options of `Start` you may want to change:

| Option | Default | What it does |
| --- | --- | --- |
| `replica.SyncInterval(d)` | 1s | How often committed changes are copied into the staging folder. Longer means fewer uploads, and more writes lost with the machine |
| `replica.Retention(d)` | 24h | How far back a restore can go at least. A snapshot of the database is uploaded every `Retention` or once a day, whichever is more often |
| `replica.StagingLimit(n)` | 1 GiB | Staging stops once staged changes not uploaded pass this size (for example, while the store is down) |
| `replica.Logger(l)` | `slog.Default()` | Gets what replication does on its own (a restore, a full copy) and the errors of its work in the background |

## A new machine

On a new machine, run the same lines. `sqlite.Open` makes an empty database, and when `Start` finds the database empty and the replica holding one, it restores the latest state of the replica into it before it returns, with every check a restore makes ([below](#restore)). The log gets one line:

```
level=INFO msg="replica: restored the database" db=/srv/app.db url=s3://my-bucket/app.db txid=0000000000000722 took=4.1s
```

"Empty" means the database holds no data: nothing in `sqlite_schema` (no table, index, view or trigger) and no page but the first, with what the WAL holds. `user_version` and `application_id` do not count, so a DSN may set them, as each connection opens: the restored database has the replica's. Replacing it loses nothing. SQLite gives the restored database the schema version and change counter of the new one, so its first page differs from the replica's: `Start` uploads that one page as the replica's next state, not the database. A URL whose path has a typo points to an empty replica, and `Start` cannot tell that from a first start: it starts a new replica there. Check the URL in that log line. A bucket, an endpoint or credentials that are wrong are errors.

Run migrations after `Start` returned, on every machine: a migration that runs first makes tables in the new database, `Start` can no longer restore into it and fails with `replica.ErrDiverged`. The same goes for a migration that another process runs, such as a command that runs before the server starts: open the database the same way and call `replica.Start` first, then migrate and close it, or run it only once the server's `Start` returned.

If the replica's pages are of another size than the new database's (8192 bytes against the default 4096, say), the database is restored with its own page size and uploaded whole as the replica's next state, with a warning in the log. To keep 8192, open the database with `_pragma=page_size(8192)`.

## What changes for your program

- **Writes never wait for S3.** Commits are copied into a staging folder beside the database (`app.db-replica/`) and uploaded in the background. A slow or down store never slows a write or makes it fail.
- **The database stays in WAL mode, and the replicator runs the checkpoints.** While replication runs, `PRAGMA wal_checkpoint`, setting `wal_autocheckpoint`, any `journal_mode` other than WAL and `locking_mode=EXCLUSIVE` return an error, also on connections that were open before `Start` and in statements prepared before it. The replicator checkpoints every time the WAL grows by 4000 frames (about 16 MB with 4 KiB pages). Once the WAL passes `_wal_limit` (64 MiB by default), the checkpoint waits up to 100 ms for readers so the WAL can start over, just as the driver does without replication ([architecture.md](architecture.md#a-limit-on-the-length-of-the-wal)). Frames still held by a read transaction stay, so a read that never ends lets the WAL grow. Snapshots and full copies read the whole database like any other reader, so the WAL grows by whatever is written while they run. On a large database or a slow disk, it grows by more than 4000 frames.
- **Only this driver in this process is tracked.** If another process (such as the sqlite3 shell or another program) writes and checkpoints the file, the replicator finds that it missed changes, stages a full copy of the database and logs it. Nothing is lost, but the whole file must be uploaded.
- **A failed sync of the WAL or the database costs a full copy.** Either one stops the WAL, and the replicator learns only that it stopped. When the sync of the WAL failed, the writes cut from it may already have been uploaded. When the sync of the database failed, nothing is cut. Either way, once the WAL works again the replicator stages a full copy of the database and logs it ([architecture.md](architecture.md#when-a-sync-of-the-wal-or-the-database-fails)).
- **Only one process can replicate a database file at a time,** and one `Start` per file in a process. A second one fails while the first runs.
- **A replicated file cannot be attached.** Running `ATTACH` on it fails, whether from another database's connection or its own, because writes through `ATTACH` would go around the replicator. Likewise, `Start` fails while a connection has the file attached.
- **Disk:** the staging folder holds unuploaded changes and the last full copy of the database. Leave room for `StagingLimit`, your largest transaction, a snapshot and your largest merge. Staging stops only after pending data passes `StagingLimit`, so the final staged write (such as a large transaction) can push usage above the limit. Snapshots and merges also use the folder for a while. A snapshot needs one copy of the database. A merge downloads all of its input files (up to 256) before writing the merged output beside them, so a database that rewrites most of its pages every minute may need space for many copies of itself during an hourly merge. A restore on a new machine needs room for one more copy of the database while it runs.
- **CPU:** copying each commit costs a little on the writer's side. [Benchmarks](benchmarks.md#replication) has the numbers.

## How far behind the copy is

When the store is up and nothing is backlogged, the copy is usually `SyncInterval` plus one upload behind the last commit. Files upload one at a time and pause while a merge or snapshot runs, so the copy can fall further behind after an outage or against a distant store.

If a write must reach the store before you go on, call `replica.Sync`: once it returns without an error, everything committed before the call is in the store. The `Point` it returns names that state, and a restore can go back to it later:

```go
p, err := replica.Sync(ctx, db)
```

A `Point` has a `TXID` and a `Time`. A TXID numbers replica files the same way Litestream does: each copy into staging gets one TXID and holds every commit since the previous copy. Restore points fall at file boundaries, not individual commits.

## Health

`replica.Status` gives a `replica.State`, where replication of a database is: the newest state in the replica, how long the oldest commit not in the replica yet has waited, the bytes waiting, and what keeps the replica behind. For a health check:

```go
s, err := replica.Status(db)
if err != nil || s.Err != nil || s.Lag > time.Minute {
	w.WriteHeader(http.StatusServiceUnavailable)
}
```

`s.Err` is nil when nothing keeps the replica behind. It is the error of the last upload, an error matching `replica.ErrStagingFull` while staging is stopped, or one matching `replica.ErrConflict` once uploads stopped for good. `sqlite.Stats()` reports the same numbers in `Replica`, for a status page with everything ([stats.md](stats.md)).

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

Writes go on as usual and changes pile up in the staging folder. Any request that fails with a temporary error (no response, 5xx or 429) is tried again up to twice within a second or two, so an occasional dropped connection or brief 503 does not fail the job. After that, the job tries again with longer waits after each failure, up to a minute apart, and logs each failure.

Once staged changes pass `StagingLimit`, staging stops and the log gets an error matching `replica.ErrStagingFull`, which `Status` also shows. Checkpoints still run, so the WAL does not grow because the store is down. When the store comes back and the staged files finish uploading, the replicator uploads a full copy of the database and goes on staging from there. Changes written while staging was stopped do not have their own restore points. If the machine is lost while the store is down, any unuploaded changes are lost with it: no design can keep them while the store cannot be reached.

## Rolling back after a bad deploy

To bring the database back to how it was before a bad deploy or a migration that went wrong, with the program stopped (as a one-off command, or a flag of your program):

1. Stop the program. Its `db.Close` uploads its last writes.
2. Move the database away, which keeps it as it was, and restore the state you want:

```go
for _, s := range []string{"", "-wal", "-shm", "-replica"} {
	os.Rename("app.db"+s, "app.db.before"+s) // a file that is not there is skipped
}
p, err := replica.Restore(ctx, "app.db", store, replica.At(t))
```

3. Start the program as usual. `Start` finds the restored database and uploads it as the replica's next state, once, and logs it. The replica then goes on from the restored state, and the states after it stay in the replica's history.

`replica.At(t)` picks the state just before `t`. A `Point` that `Sync` returned picks one exactly: `replica.AtTXID(p.TXID)`. `Restore` fails, and lists what is there, if anything of the old database is still in place. Nothing of the old database is lost: what the replica did not have yet (writes not uploaded when it stopped) is in `app.db.before`. To undo the rollback, do the same three steps with the time before the rollback, or move `app.db.before*` back and call `replica.Replace` once ([below](#a-database-put-in-place-by-hand)).

Step 3 only takes the replica over if no one wrote to it since the restore. If another machine did (the program was not stopped everywhere), `Start` fails with `replica.ErrDiverged` and uploads nothing.

## Moving to another machine

Stop the program on the old machine first: its `db.Close` uploads the last writes. Then start the program on the new machine with no database there: `Start` restores the replica into it, as on [a new machine](#a-new-machine).

If the old program still runs when the new one starts, one of them is refused on its next upload and stops uploading with `replica.ErrConflict` ([limits](#one-replicator-per-replica)). Its writes stay in its local database.

## Checking that the backup restores

A backup never restored is not known to be one. `replica.Verify` restores the replica into a temporary file, with every check a restore makes, and removes it:

```go
p, err := replica.Verify(ctx, store)
```

It only reads the replica, so it can run anywhere, at any time, beside the program. It needs room for one copy of the database in `os.TempDir()`. Run it now and then, from a job of its own.

## Restore

`replica.Restore(ctx, "app.db", store)` rebuilds a database from the replica, to go on replicating from it: the latest state, or the one `replica.At` or `replica.AtTXID` picks. It downloads the newest snapshot that fits and every file after it. It checks each file's own checksum, the database's checksum after applying it, and the database's checksum before applying it when it starts where the previous file ended. It then runs `PRAGMA integrity_check` on the result, and puts the database in place only after every check passes. It never writes over a database, nor beside a WAL, journal or staging folder that is there. Run it with the program stopped.

The next `Start` goes on from the restored database: with no upload after a restore to the latest state, and with the upload of [step 3](#rolling-back-after-a-bad-deploy) after a restore to an earlier one.

`replica.RestoreFile(ctx, "copy.db", store)` makes a copy, to look at or to hand on, with the same checks. It never writes over a file and leaves nothing beside it. A copy of an earlier state never takes the replica over: `Start` on it fails with `replica.ErrDiverged`.

## A database put in place by hand

When the database and the replica went apart, `Start` fails with `replica.ErrDiverged` and an error that says where each is and the two ways on. It happens on a new machine where something wrote to the database before `Start` (a migration, a test, another process), after a database was imported, repaired or copied in by hand, and when another machine wrote to the replica.

Most often the replica holds the data you want. Then stop the program, move the database, its `-wal` and its `-replica` folder away, and start again, with `Start` called before anything writes to the database, migrations too, also those another process runs: `Start` restores the replica.

Only when the local database is the one to keep, and what the replica holds after it is to go, call `replica.Replace` in place of `replica.Start`, once:

```go
err := replica.Replace(ctx, db, store)
```

It uploads the database whole as the replica's newest state. The replica's states before it can still be restored for `Retention`, and are gone after that. Where the replica already leads to the database, `Replace` is `Start`, so a `Replace` left in the code uploads nothing more. `Replace` refuses a database with no table in the place of a replica of more than one page, which is most often a database made again by mistake.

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

- **On one machine, this is enforced per database file.** A second `Start` on the same file gets an error. It does not stop two different files, such as a copy of the database, from replicating to the same URL.
- **Across machines, your program must see to it.** S3 has no way to let only the holder of a lease write, so no replicator can enforce this on S3, Litestream included.
- **What the replicator catches.** Every file uploads only if its key does not exist yet, so a second replicator from the same history is refused on its first upload and stops with `replica.ErrConflict`. Before uploading, if it has not checked for 5 minutes, the replicator also checks that the replica still ends where it left it. Together, these catch a second replicator during normal running and after one of them lost access to the store.
- **What it can miss.** Some races can slip past these checks, such as an old machine that still runs while a new one takes over, and whose files the new one merged and deleted at the wrong moment. Two histories can then end up in the replica. Because a restore checks every checksum, it never builds a mix of the two, but it may fail or bring back the old machine's history.
- **When moving a database to another machine:** stop the old program before the new one starts ([above](#moving-to-another-machine)).

`Start` checks that the store refuses a second write to the same key (`If-None-Match`). If the store does not, `Start` fails with `replica.ErrNoConditionalWrites` unless the option `replica.SingleWriter()` says your program makes sure only one process replicates.

### Restoring to a time

`At` picks files by the times in their headers, taken from the clock of the machine that staged them. A restore checks the first skipped file in each level and trusts the times of later files, as `litestream restore` does. If that clock moved backward, restoring to a time may give a state slightly before or after the time asked. Restoring by TXID or to the latest state ignores times.

### What is left out

- No client-side encryption: it would make the replica unreadable by `litestream restore`. Data goes over HTTPS, and the bucket's own encryption at rest applies.
- No read replicas, no other kind of storage, no command line tool.
- Replication is asynchronous: a commit returns before it reaches the store.

## What the store holds

The replica at `s3://bucket/path` stores LTX files under `path/`: level 0 holds one file per copy into staging, level 1 merges new level 0 files every minute, level 2 merges level 1 files every hour, and level 9 holds snapshots. Level 0 files are deleted 30 minutes after a level 1 file takes them in. After that, single TXIDs inside that level 1 file can no longer be restored. Restoring to a time inside that range gives the state at the end of the last file made before that time: usually up to a minute earlier, or more after an outage when one merge takes in everything staged during the outage. The replica keeps the newest snapshot taken before the `Retention` cutoff, plus every snapshot after it, and deletes older snapshots and the files only they needed.

An idle database makes no requests once this work finishes. An active database uploads one file every `SyncInterval`, one whenever the WAL grows by 4000 frames, and one for each `Sync` call, plus the merges.

`litestream restore` v0.5.18 rebuilds the exact same database at every point the replica can still restore, both by TXID and by any time both tools accept. Tests check this ([testing.md](testing.md#the-s3-client-and-the-replica)).

## Stores

The replicator is tested against MinIO. AWS S3 and Cloudflare R2 support the conditional writes it needs. Any store that speaks the S3 API, uses SigV4 signing and supports `If-None-Match: *` on PUT and multipart upload completion works the same way. For a store without conditional writes, pass `replica.SingleWriter()` and make sure on your own that only one process replicates.
