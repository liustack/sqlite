---
summary: 'What limits the writes of one database file (the disk sync, then the CPU), what to do about it in order (a faster machine first, then several database files), how many writes a second each step gave on one 4-core machine, how to choose what goes in which file, and what splitting costs'
read_when:
  - Worried that writes will hit the ceiling of one SQLite file
  - Deciding whether to split a database into several files, and how
  - Asked how far SQLite goes on one server
  - Setting up replication, a queue or backups for a program with several database files
audience: users
---

# Scaling writes

English · [简体中文](scaling.zh-CN.md)

One SQLite file takes one writer at a time. The driver puts the autocommit writes that wait together into one commit (see [group-commit.md](group-commit.md)), so one file took 57,000 small inserts a second with `synchronous=FULL` and over 300,000 with `NORMAL` on a 4-core VM (the numbers are below). When that is not enough, do these in order:

1. **Find what limits the writes, and scale up.** A faster disk or a faster CPU costs no change in your program.
2. **Then split the data into several database files.** Each file has its own write lock, so writes to different files run at the same time.

## 1. Scale up first

What stops a write depends on `synchronous`:

- **`synchronous=FULL`** (SQLite's own, and the driver's default) syncs the disk on every commit, so a commit that returned is on the disk after a power loss. The disk's speed of syncing is then the limit. Group commit helps by putting many writes behind one sync.
- **`synchronous=NORMAL`** syncs only when the WAL is checkpointed. A commit that returned survives a crash of the program but the last ones can be lost on a power loss. There is no sync to wait for, so what is left is the work of the CPU and the system calls.

In the test below, on a Google Cloud VM with 4 cores and one persistent disk, 64 goroutines each inserted small rows into one file:

- With `FULL`, the disk did 1,700 syncs a second for that file, and the writes came to 57,000 rows a second, about 33 rows behind each sync.
- With `NORMAL`, the same program wrote 322,000 rows a second, with about 2 of the 4 cores busy.

So the first questions are whether you need `FULL`, and how fast your disk syncs. With `FULL`, a disk that syncs faster moves the ceiling up without splitting anything. Choose `NORMAL` only if losing the last commits on a power loss is acceptable.

## 2. Then split into several files

The test: a Go program in one process, 64 or more goroutines, each doing `db.Exec("INSERT INTO t(a,b) VALUES(?,?)", 42, "hello world")` in a loop for 10 seconds, spread over 1, 2, 4 or 8 files, each opened with its own `sqlite.Open`. A table below is the median of 3 runs, with the lowest and highest run in brackets.

Machine: a Google Cloud VM, AMD EPYC 7B13 with 4 cores, Linux 7.0, Go 1.27.4, one 100 GB persistent disk. Rows a second, committed:

**64 goroutines in all, spread over the files:**

| Files | `NORMAL` | `FULL` | Disk syncs a second with `FULL` |
| --: | --: | --: | --: |
| 1 | 322k (312k to 323k) | 56.7k (54.0k to 58.0k) | 1,700 |
| 2 | 326k (318k to 327k) | 57.9k (55.9k to 58.4k) | 3,600 |
| 4 | 53.3k (53.1k to 53.4k) | 29.0k (28.9k to 29.2k) | 3,400 |
| 8 | 48.9k (48.9k to 49.6k) | 14.0k (13.9k to 14.0k) | 2,900 |

**64 goroutines for each file:**

| Files | `NORMAL` | `FULL` | Disk syncs a second with `FULL` |
| --: | --: | --: | --: |
| 1 | 302k (292k to 303k) | 52.9k (51.3k to 53.8k) | 1,600 |
| 2 | 455k (437k to 455k) | 101.7k (99.8k to 104.1k) | 3,100 |
| 4 | 73k (67k to 76k) | 122.0k (121.4k to 123.8k) | 3,500 |

What the tables say:

- **With `FULL`, a split helps when each file has enough writers of its own.** Two files with 64 writers each wrote 1.9 times as many rows as one file, four files 2.3 times. The disk did 3,500 syncs a second by then, about twice what one file got out of it, and it is the ceiling here: more files after that add nothing. With 16 writers a file, `FULL` wrote 15.6k, 28.9k, 28.9k and 28.2k rows a second for 1, 2, 4 and 8 files.
- **Cutting the same 64 writers into more files only makes each batch smaller.** The syncs go up, and the rows behind each sync go down, until the disk is the limit. One file already used every sync well.
- **With `NORMAL`, two files with 64 writers each wrote 1.5 times as many rows as one, and four files wrote 4 to 6 times fewer than one.** With 4 files the program used less than one core, and nearly two thirds of its CPU time was in system calls (the file locks and the writes of the WAL). The disk did about 110 syncs a second, so neither the CPU nor the disk was the limit. We did not find why, so do not take for granted that more files are faster: on this machine, with `NORMAL`, two files were the best and four were worse than one.

The numbers are of this machine. Measure with your own writes before you split, and keep the split only if it moves them.

## What each file costs

One `sqlite.Open` with 64 goroutines busy on it, measured in the same runs. The program had 3.7 MB resident before it opened anything:

| Files | Resident memory after the writes | After 3 s of reads | Open file descriptors (7 before) |
| --: | --: | --: | --: |
| 1 | 28.8 MB | 57.8 MB | 137 |
| 2 | 29.3 MB | 58.5 MB | 139 |
| 4 | 28.7 MB | 57.5 MB | 143 |
| 8 | 28.6 MB | 57.0 MB | 151 |

The 64 goroutines are the same in each row, so the memory follows the connections in use, not the number of files: about 0.4 MB for each connection that writes and 0.8 MB for each that reads (a page cache of up to 2 MiB). With 8 files and 128 goroutines it was 40 MB after the writes and 97 MB after the reads. A connection takes 2 file descriptors, and each file 2 more, in every row above.

`sqlite.Open` sets a pool of up to 128 connections for its file, so 8 files can hold up to 1,024. A program with many files sets a pool for each, `db.SetMaxOpenConns(16)` and `db.SetMaxIdleConns(16)`, to the number of writers that file really has. An idle connection is closed after 5 minutes and gives its memory back.

## How to choose what goes in which file

- **Tables written in one transaction stay in one file.** So do tables that reference each other.
- **A queue stays with the data its `PublishTx` writes go with.** `PublishTx` publishes in your transaction, and a transaction cannot reach two files (see below). The queue's own tables are then in the same backup and the same replica as your data.
- **Split by domain** when the parts never write together in a transaction: orders in one file, an event log or metrics in another. A log that is written all the time is the usual first one to leave.
- **Split by tenant** when each tenant's data is closed: nothing joins across tenants and no transaction touches two. A file for each tenant makes many files, so open them when needed, close the idle ones with `db.Close`, and mind the memory above.

## What splitting costs

- **No transaction over several files.** `ATTACH` lets one connection use two files, but in WAL mode SQLite commits each file on its own: if the machine dies in the middle of a commit that wrote two files, one file may have the changes and the other not ([SQLite](https://www.sqlite.org/lang_attach.html)). The driver does not merge such writes either. Plan the data so that no write needs both files.
- **No foreign key over files.** A foreign key names its parent table without a database name, so the parent must be in the same file: `REFERENCES b.p(id)` is a syntax error. Keep the check in the program, or keep the two tables together.
- **`ATTACH` is for reads.** A connection that ran `ATTACH` leaves group commit for good, and its write transactions take the write lock of every attached file, so the writers of those files wait for it (see [database-is-locked.md](database-is-locked.md#when-it-can-still-come)). A transaction marked read-only takes no write lock, so a read of two files in one is fine. A replicated file cannot be attached at all.
- **One `sqlite.Open`, one `replica.New` and one backup for each file.** A replicator has its own goroutines, staging folder, URL and connection to the store (see [replication.md](replication.md#start)). After a lost machine each file is restored on its own, so the files can end up to a second apart from each other.
- **Joins and counts over files happen in Go.** Read each file and put the results together in the program.

## How far it goes

On the machine above, `FULL` went from 53k rows a second with one file to 122k with four, and stopped there because the disk was at its limit of syncs. After that, a faster disk is the next step, not more files. With `NORMAL` one file wrote 302k rows a second and two files 455k. This page covers one machine.
