---
summary: 'How to keep a copy of a database in S3-compatible storage with the replica package, restore it, what happens when the machine is lost and what the store costs, what replication changes for the program, and its limits'
read_when:
  - Setting up replication of a database, or restoring one
  - Asked what the replicator guarantees, or what happens while the store is down
  - Asked what a lost machine means for the data, or what replication costs on R2
  - Moving a replicated database to another machine
  - Changing the user-facing behavior of replica
audience: users
---

# Replication

English · [简体中文](replication.zh-CN.md)

The `replica` package keeps a copy of a database in S3-compatible storage (AWS S3, Cloudflare R2, MinIO and the like), a second or so behind the live file, so that a lost machine costs seconds of writes, not the database. It runs inside your program: there is no other process to deploy. The copy is laid out as Litestream lays it out, so `litestream restore` can rebuild it too.

## Start

Start the replicator before opening the database, and close it after:

```go
r, err := replica.New(ctx, "app.db", replica.Config{
	URL: "s3://my-bucket/app.db?endpoint=https://<account>.r2.cloudflarestorage.com&region=auto",
})
if err != nil {
	return err
}
defer r.Close()

db, err := sqlite.Open("app.db")
```

To replicate multiple databases, call `New` once per file with a distinct URL, and open each file after its `New` call. Each replicator has its own goroutines, staging folder and store connection.

`URL` has the form `s3://bucket/path`. Its query parameters accept `endpoint` (default `https://s3.<region>.amazonaws.com`) and `region` (default `AWS_REGION`, or `us-east-1` if unset). R2 uses `region=auto`. Plain `http://` endpoints are refused unless `AllowHTTP` is set (for example, for a local MinIO).

By default, credentials come from `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN`. You can override them with `Config.Credentials`, using `replica.StaticCredentials` for fixed keys or your own `CredentialsProvider` (for example, wrapping the AWS SDK's instance role provider). No replicator error, status or log line shows the secret or the session token.

The settings you are most likely to change:

| Setting | Default | What it does |
| --- | --- | --- |
| `SyncInterval` | 1s | How often committed changes are copied into the staging folder |
| `Retention` | 24h | Minimum restore window. A database snapshot is uploaded every `Retention` or once a day, whichever is more frequent |
| `StagingLimit` | 1 GiB | Staging stops once staged, unuploaded changes exceed this size (for example, while the store is down) |
| `OnError` | none | Receives errors from background work. Log them |

## What changes for your program

- **Writes never wait for S3.** Commits are copied into a staging folder beside the database (`app.db-replica/`) and uploaded in the background. A slow or down store never slows a write or makes it fail.
- **The database stays in WAL mode, and the replicator controls checkpoints.** While replication runs, `PRAGMA wal_checkpoint`, setting `wal_autocheckpoint`, any `journal_mode` other than WAL and `locking_mode=EXCLUSIVE` return an error. The replicator checkpoints every time the WAL grows by 4000 frames (about 16 MB with 4 KiB pages). Once the WAL passes `_wal_limit` (64 MiB by default), the checkpoint waits up to 100 ms for readers so the WAL can reset, just as the driver does without replication ([architecture.md](architecture.md#a-limit-on-the-length-of-the-wal)). Frames still held by a read transaction stay, so a read that never ends lets the WAL grow. Snapshots and full copies read the whole database like any other reader, so the WAL grows by whatever is written while they run. On a large database or a slow disk, it grows by more than 4000 frames.
- **Only this driver in this process is tracked.** Open the database with this driver after calling `New`. If another process (such as the sqlite3 shell or another program) writes and checkpoints the file, the replicator detects the missed WAL changes, stages a full copy of the database and reports it to `OnError`. Nothing is lost, but the whole file must be uploaded.
- **A failed sync of the WAL or the database costs a full copy.** Either one stops the WAL, and the replicator learns only that it stopped. When the sync of the WAL failed, the writes cut from it may already have been uploaded. When the sync of the database failed, nothing is cut. Either way, once the WAL works again the replicator stages a full copy of the database and reports it to `OnError` ([architecture.md](architecture.md#when-a-sync-of-the-wal-or-the-database-fails)).
- **Only one process can replicate a database file at a time.** A second `New` on the same file fails while the first is running.
- **A replicated file cannot be attached.** Running `ATTACH` on it fails, whether from another database's connection or its own, because writes through `ATTACH` would bypass the replicator. Likewise, `New` fails if any connection currently has the file open or attached.
- **Disk:** the staging folder holds unuploaded changes and the last full copy of the database. Leave room for `StagingLimit`, your largest transaction, a snapshot and your largest merge. Staging stops only after pending data passes `StagingLimit`, so the final staged write (such as a large transaction) can push usage above the limit. Snapshots and merges also use the folder temporarily. A snapshot needs one copy of the database. A merge downloads all of its input files (up to 256) before writing the merged output beside them, so a database that rewrites most of its pages every minute may need space for many copies of itself during an hourly merge.
- **CPU:** copying each commit costs a little on the writer's side. [Benchmarks](benchmarks.md#replication) has the numbers.

## How far behind the copy is

When the store is up and nothing is backlogged, the copy is usually `SyncInterval` plus one upload behind the last commit. Files upload one at a time and pause while a merge or snapshot runs, so the copy can fall further behind after an outage or against a distant store. If a write must reach the store before you continue, call `r.Sync(ctx)`: when it returns nil, everything committed before the call is in the store.

`r.Close()` stages any remaining changes, checkpoints and tries for up to 10 seconds to upload them. Anything not uploaded in time stays staged for the next `New` to upload. If staging was stopped at `StagingLimit`, `Close` uploads the staged files first, then stages a full copy covering later commits and uploads it within the same 10 seconds. If the store is still down, `Close` returns an error matching `replica.ErrStagingFull`, and the next `New` stages and uploads that full copy.

`r.Status()` reports replication progress: the last staged TXID, the last uploaded TXID, the bytes waiting and the last upload error. A TXID numbers replica files the same way Litestream does: each copy into staging gets one TXID and holds every commit since the previous copy. Restore points fall at file boundaries, not individual commits.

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

When a write must not be lost even then, call `r.Sync(ctx)` before you answer the request: once it returns nil, the write is in the store.

### What it costs on R2

An active database uploads about one file a second while writes happen and nothing while idle, plus one merge per minute and one per hour. R2 counts each upload as a Class A operation: 1 million a month are free, then $4.50 per million, with free downloads ([R2 pricing](https://developers.cloudflare.com/r2/pricing)). A database written to every second of a 30-day month makes about 2.6 million uploads, costing about $7. A database written to for fewer than about 11 days' worth of seconds stays in the free tier. Setting `SyncInterval` to 3 s also keeps any database in the free tier, making the window about 3 s.

## While the store is down

Writes continue normally and changes accumulate in the staging folder. Any request that fails with a temporary error (no response, 5xx or 429) is retried up to twice within a second or two, so an occasional dropped connection or brief 503 does not fail the job. After that, the job retries with longer waits after each failure, up to a minute apart.

Once staged changes pass `StagingLimit`, staging stops and `OnError` receives an error matching `replica.ErrStagingFull`. Checkpoints still run, so the WAL does not grow because the store is down. When the store comes back and the staged files finish uploading, the replicator uploads a full copy of the database and resumes staging from there. Changes written while staging was stopped do not have their own restore points. If the machine is lost while the store is down, any unuploaded changes are lost with it: no design can keep them while the store cannot be reached.

## Restore

```go
txid, err := replica.Restore(ctx, "app.db", replica.Config{URL: url}, replica.RestoreOptions{})
```

`RestoreOptions` chooses which state to restore: the latest (default), a specific `TXID`, or the state before a given time (`At`). Restore downloads the newest matching snapshot and every file after it. It verifies each file's own checksum, the database checksum after applying it, and the database checksum before applying it when it starts where the previous file ended. It then runs `PRAGMA integrity_check` on the result, and puts the database in place only after every check passes. Restore never overwrites an existing database, and refuses to write beside another database's WAL, journal or staging folder.

Restore leaves the replica's last file in the staging folder so `New` can continue from it. After restoring to the latest state, `New` resumes without a full copy. After restoring to an earlier state, the database and the replica have diverged, so `New` fails with `replica.ErrDiverged` unless `Config.FreshStart` is set, in which case it uploads a full copy as the replica's next TXID.

## Limits

### One replicator per replica

A replica must have one replicator writing to it.

- **On one machine, this is enforced per database file.** A second `New` on the same file gets an error. It does not stop two different files, such as a copy of the database, from replicating to the same URL.
- **Across machines, your program must enforce it.** S3 has no way to restrict writes to a lease holder, so no replicator can enforce this on S3, including Litestream.
- **What the replicator catches.** Every file uploads only if its key does not exist yet, so a second replicator from the same history is refused on its first upload and stops with `replica.ErrConflict`. Before uploading, if it has not checked for 5 minutes, the replicator also checks that the replica still ends where it left it. Together, these catch a second replicator during normal operation and after one of them loses access to the store.
- **What it can miss.** Certain races can slip past these checks, such as an old machine that still runs while a new one takes over, and whose files the new one compacted and deleted at the wrong moment. Two histories can then end up in the replica. Because restore verifies every checksum, it never produces a mix of the two, but it may fail or restore the old machine's history.
- **When moving a database to another machine:** use your own lock or lease to stop the old replicator before starting the new one, and set `Config.SingleWriter`.

`New` checks that the store rejects a second write to the same key (`If-None-Match`). If the store does not, `New` fails with `replica.ErrNoConditionalWrites` unless `SingleWriter` is set to confirm your program guarantees a single writer.

### Restoring to a time

`At` selects files using the timestamps in their headers, taken from the clock of the machine that staged them. Restore checks the first skipped file in each level and trusts the timestamps of later files, matching `litestream restore`. If that clock moved backward, restoring to a time may return a state slightly before or after the requested time. Restoring by TXID or to the latest state ignores timestamps.

### What is left out

- No client-side encryption: it would make the replica unreadable by `litestream restore`. Data goes over HTTPS, and the bucket's own encryption at rest applies.
- No read replicas, no other kind of storage, no command line tool.
- Replication is asynchronous: a commit returns before it reaches the store.

## What the store holds

The replica at `s3://bucket/path` stores LTX files under `path/`: level 0 holds one file per copy into staging, level 1 merges new level 0 files every minute, level 2 merges level 1 files every hour, and level 9 holds snapshots. Level 0 files are deleted 30 minutes after a level 1 file absorbs them. After that, individual TXIDs inside that level 1 file can no longer be restored. Restoring to a time inside that range returns the state at the end of the last file created before that time: usually up to a minute earlier, or more after an outage when one merge combines everything staged during the outage. The replica keeps the newest snapshot taken before the `Retention` cutoff, plus every snapshot after it, and deletes older snapshots and the files only they needed.

An idle database makes no requests once this work finishes. An active database uploads one file every `SyncInterval`, one whenever the WAL grows by 4000 frames, and one for each `Sync` call, plus the merges.

`litestream restore` v0.5.18 rebuilds the exact same database at every point the replica can still restore, both by TXID and by any time both tools accept. Tests verify this ([testing.md](testing.md#the-s3-client-and-the-replica)).

## Stores

The replicator is tested against MinIO. AWS S3 and Cloudflare R2 support the conditional writes it needs. Any store that speaks the S3 API, uses SigV4 signing and supports `If-None-Match: *` on PUT and multipart upload completion works the same way. For a store without conditional writes, set `SingleWriter` and ensure on your own that only one replicator writes.
