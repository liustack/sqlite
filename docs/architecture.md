---
summary: 'How the driver is built: the layers from the SQLite C to database/sql, how the C becomes Go assembly, what the Go host gives SQLite, group commit, how replication follows the database, the rules for making the engine faster, and the routes that were left out and why'
read_when:
  - Starting work in this repository
  - Changing the generator, the C tree or the compile options of SQLite
  - Deciding where a new piece of code goes
  - Asked why the driver does not use cgo, modernc, wasm or a shared library
audience: users
---

# Architecture

English · [简体中文](architecture.zh-CN.md)

## Layers

```mermaid
flowchart TB
    app["Your program, through database/sql"] --> drv["Driver (root package)<br>one writer per file, group commit"]
    drv --> api["internal/csqlite<br>the C API and the Go host:<br>shadow stacks, malloc, mutexes"]
    api --> eng["SQLite as Go assembly<br>generated from engine/"]
    eng -- "VFS and mutex calls" --> api
    api --> vfs["internal/vfs<br>files, locks, shared memory"]
    vfs --> os["The kernel"]
```

From the bottom up:

1. **The C tree** (`engine/`): the SQLite amalgamation as released, the compile options (`engine/sqlite.c`), a VFS and mutexes that call Go (`engine/os.c`, `engine/host.h`) and a small libc (`engine/libc/`). It is compiled freestanding, with no system headers.
2. **The generator** (`internal/goasm/gen/`): turns the C tree into Go assembly, one Go function per C function, and a Go file that declares them. Maintainers run it (`make gen`). Users never do.
3. **The engine package** (`internal/csqlite`): the generated Go assembly and its declarations, checked in, with the Go host beside them: shadow stacks, polls, malloc, mutexes, the callbacks of the VFS, and the small C API the driver calls.
4. **The files** (`internal/vfs`): pure Go, no engine. SQLite's file and lock rules on linux and darwin, as os_unix keeps them: the connections of one process to a database share one set of locks, kept apart from each other in memory, and the kernel is asked only when the process's lock changes. Each slot of the WAL index has its own state and its own lock. A reader that takes a read slot the process has locked counts itself in with one atomic step, and the write slot has a lock no reader takes: a goroutine that sleeps on a lock waits long for a core when every core is busy. A connection that asks for a slot exclusive is refused it at once while another connection holds the slot, takes it or gives it back, and waits only for what leaves the slot with no holder (see [When every core is busy](busy-cores.md)). The kernel locks are OFD locks (locks that belong to an open file), so closing one connection never drops the locks of another. The `-shm` file is mapped for WAL. On windows the files and locks are those of os_win: each connection takes its `LockFileEx` locks on a handle of its own, and Windows keeps the locks of every handle apart, so the connections of one process exclude each other as processes do. The `-shm` is mapped with `CreateFileMapping`, a view per region, and each connection locks its slots on its own handle of it. The byte ranges are those of os_unix and os_win, so SQLite built from C can use a database at the same time.
5. **The driver** (the root package): `database/sql/driver` on top of that API, with one writer per database file and group commit.

## From C to Go assembly

`make gen` runs `scripts/gen-engine.sh`, which runs the generator over `engine/sqlite.c`, `engine/libc/string/*.c`, `engine/libc/math/*.c` and `engine/libc/math.c`:

```mermaid
flowchart LR
    c["engine/<br>SQLite, os.c, libc"] -->|clang| ir["LLVM IR<br>per file"]
    ir -->|"llvm-link, opt"| mod["one module"]
    mod -->|"shadow-stack pass"| mod2["locals on the<br>shadow stack, polls"]
    mod2 -->|llc| mc["machine code"]
    mc -->|"generator"| goasm["Go assembly<br>internal/csqlite"]
    goasm -->|"go build, then<br>the post-link check"| bin["binary"]
```

1. clang compiles each file to LLVM IR with the flags of `engine/flags.sh` and the generator's own (target, frame pointer, no tail calls, registers Go keeps).
2. llvm-link joins the files, and the optimizer runs once more over the whole module.
3. The shadow-stack pass (`internal/goasm/gen/pass/`, an LLVM plugin) moves every local whose address is taken onto a stack of its own that the host gives, since Go's stack moves when it grows. It puts a poll in every loop, so that Go can stop the goroutine, and passes the extra arguments of a variadic call in a block on that stack.
4. llc writes the machine code. The generator rewrites each function as Go assembly: Go's prologue with its stack check, the arguments from Go's stack, each call made the way Go calls.
5. A check reads the linked binary and holds each function to what llc wrote.

SQLite needs no edit for this. SQLite 3.54.1 lowers whole on both targets: about 1900 functions with FTS5, R*Tree and the math functions, no stub, 14 MB of assembly in under a minute, and the post-link check passes on a linux/arm64 and a linux/amd64 binary.

### Writable data

SQLite keeps 33 writable globals: its configuration, the state of its allocator and page cache, the tables of built-in functions it links together at start. They are shared by the whole process, as a Go global is, so they go into the one Go data symbol with the read-only data, which is then written without RODATA. The read-only data of SQLite becomes writable memory with it. SQLite never writes it.

The lowering can only rewrite a reference to data that takes an address: a direct load would have to become a copy in the body of the function, which is wrong for data that changes. So the generator makes every writable global external and preemptible in the IR before llc runs (`ExposeWritableData`). Position-independent code then reaches each one only through a load of its address from the GOT, and the lowering turns that load into the address in the data symbol. x86 sometimes folds the load into a compare, an add or a subtract (`cmpq sym@GOTPCREL(%rip), %rdi`). For those globals the data symbol ends in an 8-byte slot holding the global's address, and the instruction reads the slot. A direct reference to writable data stops the build. `SQLITE_OMIT_WSD` was tried and does not fit: it leaves 21 of 33 globals writable (3.50.4), and makes each read of the configuration look it up.

A constant that holds pointers has the same problem when C copies it: a local array or struct with an initializer (FTS5's table of built-in tokenizers) is a memcpy from a constant, which llc turns into direct loads of it. The lowering cannot copy such a constant into the body, as its pointers need relocations, so the generator sends the constants that hold pointers and that a memcpy or memmove copies through the GOT as well (`ExposeCopiedPointerTables`). Every other constant is left alone.

## The Go host

A C function `host_x` declared in `engine/host.h` becomes a call of the Go function `host_x` of `internal/csqlite`, with the shadow pointer first. The generator knows them by the prefix.

- **Shadow stacks.** Each connection has a region of 32 MiB, aligned to its size and followed by a guard page, mapped with mmap and touched only as the C uses it. Windows has no mapping that holds no memory back, so there the region is reserved and committed with `VirtualAlloc`: it counts against the commit limit, and takes memory only as the C touches it. A call into the C passes a pointer into it. Strings and out-parameters of a call are written there too, so a call allocates nothing.
- **Polls.** The C calls `host_poll` every 10000 ticks of its loops. Its stack check is where the Go runtime can stop the goroutine.
- **Room for a fault on windows/amd64.** At a fault, as a read through a bad pointer in the C, windows writes the state of the CPU below the stack pointer of the thread, and in the engine that is the goroutine's stack. Go keeps 4 KiB there, and with AMX the state takes 12.8 KiB, so near the bottom of a stack the rest lands in the heap ([golang/go#81238](https://github.com/golang/go/issues/81238)). On windows/amd64 every generated function checks, after Go's stack check, that 12 KiB more are free, and grows the stack when they are not (`roomCheck` in `internal/goasm/gen/emit.go`). Go may shrink the stack while a Go function the C calls is running (a callback, or `malloc`), in its own code, in its defers or as the runtime ends a panic it recovered, so on windows the C calls it through a generated wrapper that makes the room again after it has returned (`callText`, `engine_room_windows_amd64.go`). The code of linux and darwin is not changed: the check is inside `#ifdef GOOS_windows`. windows/arm64 has no check: the state of its CPU fits in the 4 KiB (2.5 KiB measured on GitHub's Arm runner by liustack/beastjs). The check is 4 instructions in a function with Go's stack check and 7 in one without, which loads g first, and a call into Go goes through one more function. Timed on linux/amd64 with the windows code turned on (AMD EPYC 7B13, 6 rounds that take turns, the median change of a round), transactions of inserts took 3.3% longer, queries of 10 to 1,000 rows 2.4%, an aggregate 2.0%, a point query 1.5%, and the other benchmarks of `bench/` changed by less than their noise. A fault in Go code, as a nil pointer in a Go function of a program, has only Go's 4 KiB, as in any Go program on windows, until Go fixes it.
- **Memory.** `malloc`, `realloc` and `free` are Go: size classes up to 256 KiB, each cut from spans of about 256 KiB mapped with mmap, and a mapping of its own above that. A span whose blocks are all free goes back to the system once its size class has gone a second or two without needing it, except a few kept per size class for good. It does not go back at once: a reader gives back every page of its cache when another connection has committed and takes them again as it reads, and would map and unmap memory at each commit. The size classes come in 32 arenas with locks of their own, and a connection takes its memory from the arena its shadow stack was given, the one with the fewest connections: connections that run at the same time do not wait for each other in `malloc`. Each arena keeps its own empty spans: about 160 KiB more per connection with 16 connections at work, and at most 17 MiB per arena when a connection has used every size class. An arena that has had no connection for a second or two gives them back, so a program that had many connections for a moment does not keep the empty spans of every arena. The garbage collector never sees SQLite's memory.
- **Threads.** SQLite runs in multi-thread mode: connections on many goroutines at once, each used by one at a time. `engine/os.c` installs mutexes that are Go `sync.Mutex` values (`SQLITE_CONFIG_MUTEX`, since SQLite 3.54 has no compile option for it).
- **Files.** `engine/os.c` is the VFS (named `go`). Each method calls `internal/vfs`.
- **Local time.** The `localtime` and `utc` modifiers call `localtime_r` in `engine/os.c`, which asks Go: the zone is `time.Local` (the `TZ` variable, or `/etc/localtime`). A program in an image without zone files gets UTC unless it imports `time/tzdata`.
- **Virtual tables.** A module written in Go (`WithModule`) is a `sqlite3_module` in `engine/os.c` whose methods call Go with the handle of the table or the cursor. A module made with `ModuleWritable` is a second `sqlite3_module` with `xUpdate` and the transaction methods. A write to one of its tables never merges: its Go code may keep state outside the database, which a batch that rolls back or another connection could not undo. `goClassify` looks the table up and marks such a statement as one that runs alone. Reading a Go table does not merge either, as in `INSERT INTO t SELECT ... FROM` one: each connection has its own instance of the table, which may give other rows than another connection's. SQLite puts a table it creates in the transaction without calling `xBegin`, so `xCreate` of a writable module calls it itself: every table that gets `xSync`, `xCommit` or `xRollback` had its `xBegin`. SQLite asks `xEof` after every row, so `engine/os.c` answers it from a field that Go sets after `Filter` and `Next`.
- **Go code that panics.** A function, an aggregate or a method of a virtual table that panics fails its statement, as an error would. A collation has no way to fail, so on a panic `engine/os.c` calls `sqlite3OomFault`, SQLite's own function for a failed allocation: SQLite stops the statement with `SQLITE_NOMEM` and rolls back the statement or the whole transaction, on the error path it tests for every allocation. The host reads two other internals of SQLite (below), from `engine/os.c`, which is compiled with `sqlite3.c`: `db->nVTrans`, and the links of a `Parse` to the statement it belongs to. A statement that writes and was running when another statement's error rolled its transaction back ends with an error, not with success (a rollback hook counts the rollbacks).
- **A panic in the host.** A panic in the driver's own code that SQLite calls (the VFS, the allocator, the mutexes) is a bug of the driver. The call fails, and the connection is marked broken: its C may have stopped half way, so no C runs on it again. When the connection is dropped, the driver closes in Go the files SQLite opened for it, which gives back the locks it held, those of the shared memory too. For the other connections it is as if its process had died, which SQLite recovers from. A commit the connection was making when it broke may be in the file or not, as after a crash: its call got an error either way.

## Statements kept for queries

A query run without a `*sql.Stmt` (`Query`, `QueryRow`) keeps the statement it prepared on its connection, up to 64 a connection, and the next query of the same SQL there runs that statement again instead of preparing one (`cache.go`). While its rows are open the statement is not shared: the same SQL then gets a statement of its own. Only statements that read the main database are kept. An `Exec` of one write of the main database keeps its statement the same way, but only on a connection that never changed itself, the rule of group commit: SQLite codes settings such as `foreign_keys` and `defer_foreign_keys` into a write as it prepares it, and does not always prepare it again when they change, so a write kept across such a change could skip a foreign key check. A PRAGMA, `ATTACH`, `EXPLAIN`, DDL or a statement of another schema is prepared each time, and a connection that prepares a statement that changes it (a PRAGMA that sets something, `ATTACH`, a temporary object) drops all it kept, whether the statement runs or not. After a change of the schema SQLite prepares a kept statement again by itself. Every rule is in [query-cache.md](query-cache.md).

This is what makes many readers fast. A `*sql.Stmt` takes the mutex of its `*sql.DB` at each query, even one prepared on a `*sql.Conn`, and with a few readers that mutex, not SQLite, sets the rate. A query on a `*sql.Conn` without a `Stmt` takes no lock the readers share, and with the statement kept it does not prepare again either.

## One writer per file

Inside the driver, a connection takes its file's write lock before a statement that may write (`sqlite3_stmt_readonly`, and `PRAGMA optimize`, which SQLite counts as a read although it may run ANALYZE), and gives it back once SQLite has no write transaction open on the connection: when its transaction ends, and also when SQLite refused the write before it began to write, as on a connection that only reads. Readers never take it. Without it, many writers of one process wait in SQLite's busy handler, whose sleeps grow (1, 2, 5 ms and up to 100 ms) while the writer that holds SQLite's lock waits for a thread: on an Apple M4, 64 goroutines that each insert one row took 1.7 ms per insert, and 12 µs with the lock. With cgo each call holds a thread of its own, which is why mattn/go-sqlite3 does not see this. A connection in a read transaction does not wait for the lock: it gets `SQLITE_BUSY` at once, as SQLite gives it then. In rollback journal mode the writer that holds the lock waits for that connection's read lock to go before it commits, so both would wait out the busy timeout. Writers of other processes still meet SQLite's own locks.

Readers still meet SQLite's locks in the default rollback journal mode: while a COMMIT holds the file locked, which lasts as long as its fsyncs, no connection can start a read, and a writer cannot commit while a connection reads. SQLite's busy handler sleeps for times that grow (1, 2, 5 ms and up to 100 ms) and looks again, so it can miss every gap between commits that come back to back: with writes going on, a read, or the first statement of a new connection, can wait the whole busy timeout and get `SQLITE_BUSY`, as it does with mattn/go-sqlite3 and modernc.org/sqlite. The driver puts its own busy handler in its place (`busy.go`), which knows what the connections of the process hold of the file. When a connection of the process holds the lock, it sleeps as long as SQLite's would, and is woken sooner when the lock goes: a connection that a writer of the process keeps out is woken as that writer gives the write lock back, and the writer that cannot commit because connections of the process read is woken as the last of them lets go. The connection woken takes no place among the writers, and whether it or the next writer runs first is the scheduler's choice. With every core busy the writers can win each time, so a connection that has waited half its busy timeout goes first: the write lock is held for it until it has run. A writer that holds the write lock of its process and is still kept out is kept out by another process, which tells no one when it lets go: it tries again every millisecond, so it gets in at the next pause of that process, between two of its commits or while it checkpoints, and gives up once its busy timeout has passed on the clock, its tries counted too. It does the same when what keeps it out is in its own process but not in the driver's sight: the readers that `PRAGMA wal_checkpoint(FULL)`, `RESTART` or `TRUNCATE` waits for, or the connections that hold a file attached to it. On 4 cores of linux with `synchronous=FULL`, 30 short transactions of one process beside another that wrote from 64 goroutines all the while waited 15 to 26 ms at the median and 0.08 to 0.19 s at most in 3 runs, against 0.23 to 1.03 s and 4.5 to 5.0 s before, when 2 of the 90 got `database is locked`. The busy process holds the lock 93% of the time and lets it go for some 40 µs between two commits, so a writer that tries each millisecond gets in after tens of tries. While they ran, the busy process wrote 39 000 to 42 000 rows a second, against 39 000 to 49 000 alone: it lost the lock for 3 to 4% of the time, while the other held it and until its own writer, which tries each millisecond too, saw it free. A writer of another process that gets in while this one checkpoints leaves frames the checkpoint did not copy, and then this one checkpoints once more, so that its WAL still starts over ([wal-growth.md](wal-growth.md#when-it-still-grows)). Without that, each commit made the WAL file longer, whose sync is slower, and the busy process wrote at less than half its speed. A connection that does not hold the write lock waits for another process as SQLite waits. The wait ends when the context of the call is done. On 4 cores of linux with a busy timeout of 1 s, 8 goroutines that read beside 8 that write got `database is locked` 4 to 11 times in 3 s and read 100 to 600 times a second. They now get no error and read 1 100 to 6 100 times a second, beside as many writes as before (1 300 a second). One goroutine that writes beside the 8 that read wrote 400 times a second while they read 30 to 60 times. It now writes 360 times while they read 23 000 to 29 000: it waits for reads that did not get in before. In WAL mode readers never wait for writers: use it when a program reads while it writes.

## A limit on the length of the WAL

SQLite starts the WAL over from its first frame only when a writer finds every frame copied into the database and no reader on the WAL. While reads overlap there is no such moment: the automatic checkpoints still copy the frames, but the file grows as long as that lasts, and reads slow down with it. On an Apple M4, four readers that scan a 2 MB table beside one writer left a WAL of 1.2 GB after 5 seconds.

So the connection that gives the write lock back looks at the length of the WAL, and once it is past `_wal_limit` (64 MiB by default, `_wal_limit=0` for no limit) it runs a RESTART checkpoint. That checkpoint waits up to 100 ms for the readers of the WAL to end, while new readers read the database file alone, and the next writer starts the WAL over. It holds the write lock, so writers wait with it, and one whose `busy_timeout` is shorter than the wait can get `SQLITE_BUSY` there, as behind any slow writer. In the same run with the limit, the WAL reached 80 MB one time and 127 MB another, since each try that readers hold off lets it grow by a quarter of the limit (see below), with as many writes and reads. A write took 12 µs at the median either way, and the longest took 110 ms, the wait of one such try.

When the readers do not end in time, as with a read transaction that stays open, the next try comes once the WAL has grown by another quarter of the limit: the wait is paid once in that much writing, not at each commit. So the limit is where the driver starts to try, not a length the WAL cannot pass. A read that never ends still lets the WAL grow, as in SQLite.

Short reads can hold a try off too, when enough of them overlap. SQLite has four slots for the readers of the WAL, each marked with how far its readers read, and a new reader can move a mark forward only while that slot is free. When no slot is ever free, new readers join the slot whose mark is behind, and that slot does not empty within the wait. On an Apple M4, 64 goroutines that each read in a deferred transaction and retry as soon as it fails held off 1 to 5 of 13 to 22 tries in 10 seconds, and the WAL reached 80 to 96 MiB. Sixty goroutines that each read with a single statement, beside four writers, held off none of 8. Holding new readers back during the try would let it through, but they would wait for the checkpoint and its sync, so the driver does not.

A replicated file follows the same rule in its replicator, which runs every checkpoint of that file (see [Replication](#replication)).

## Automatic checkpoints

SQLite runs an automatic checkpoint after every commit that leaves the WAL at `wal_autocheckpoint` frames or more (1000 by default). With no reader that is once each 1000 frames: the checkpoint copies them all, and the next writer starts the WAL over. While reads overlap the WAL stays longer than that, so every commit runs a checkpoint, and each syncs the WAL for the few frames the readers let it copy. Where a sync is slow the writer spends most of its time there: on linux/amd64 (4 cores, a network disk whose sync takes about 1 ms), one writer beside three readers that scan a 2 MB table spent 13 of 20 seconds in 12,000 syncs.

So the driver runs the automatic checkpoints of its connections: the connection that gives the write lock back runs one each time the WAL has grown by `wal_autocheckpoint` frames since the last one the driver ran. With no reader that is when SQLite runs its own. In the run above the writer made 3.5 times as many writes (471,000 against 134,000 in 20 seconds) with 570 syncs, and 99% of them took under 0.3 ms against 2.5 ms. The readers read 12% less (32,500 scans against 36,800), as more frames wait in the WAL for them to look through: a smaller `wal_autocheckpoint` gives reads back for writes. With `synchronous=FULL`, where every commit syncs the WAL anyway, the writes are 10% more. On an Apple M4, where a sync costs little, the numbers do not move.

What a program sees of it:

- `wal_autocheckpoint` keeps its meaning, in the DSN (`_pragma=wal_autocheckpoint(N)`) and as a PRAGMA run on a connection: one checkpoint each N frames, and none with 0.
- `PRAGMA wal_autocheckpoint` reads what was set, as before.
- A checkpoint that cannot run, as when its connection has a query open, does not count as one: the next commit that finds one due tries again. So does the second checkpoint that follows a write of another process ([One writer per file](#one-writer-per-file)).
- A connection with an attached database has SQLite's own automatic checkpoints until it detaches: they cover every database of the connection, and the driver's only the main one.
- Writers of other processes checkpoint as SQLite does, and the checkpoints of a replicated file are its replicator's.

## When a sync of the WAL or the database fails

When an fsync fails, Linux marks the pages it could not write clean. They still read back from memory and the next fsync succeeds, but once the kernel drops them they read back as the disk holds them. With `synchronous=NORMAL`, SQLite syncs the WAL only when it checkpoints, so after that sync fails, the next checkpoint copies frames that may not be on disk into the database. SQLite's own VFS lets it, and the database is damaged once the pages are dropped.

So on linux and darwin, the first failed sync of a WAL stops it in the process:

- The WAL is cut at the first byte written since its last good sync, as long as no other process has the database open. This removes the frames that may not be on disk, from the file and from memory. Writes and syncs of one WAL never overlap, so the cut never takes a commit another sync already made durable. Frames that a checkpoint may already have copied into the database are kept too: without them, older frames left in the WAL would be read in place of newer pages of the database. Such frames come from a checkpoint of another process, or of this one under `synchronous=OFF`.
- Every read, write and sync of the WAL then fails, and no connection can open it. The connections of the process that have the WAL open no longer read or write the database file either, so a checkpoint that was running copies nothing more.
- `database/sql` drops each connection of that database (main or attached) when it takes it from its pool or gives it back (`IsValid`). Connections of other databases are not touched.
- The WAL opens again once it is cut and no connection of the process has it open. The next connection, of any process, then rebuilds the WAL index from the frames on disk. Until then the WAL index still counts the frames cut, so a process that opens the database meanwhile finds it locked: it waits, and gets an error after about ten seconds.
- While another process has the database open, the WAL is not cut and stays stopped here. That process shares the WAL index, which counts the frames: it would write past a cut and read the gap as empty pages. Once it is gone, the WAL is cut if the WAL, its index and the database are still as the failed sync left them. If they are not, that process wrote or made a checkpoint meanwhile, no cut is safe any more, and the WAL opens as it is.
- When the cut itself fails, the WAL stays stopped in the process, and each open tries the cut again. When the process cannot read from the WAL index which frames a checkpoint copied, it does not cut, and the WAL stays stopped as long as the process runs.
- The replicator closes its connections at its next step and stages a full copy.

The cost: with `synchronous=NORMAL`, what was committed since the last good sync of the WAL is lost, as on a power loss. With `synchronous=FULL` nothing told committed is lost, since a commit whose sync failed never joined the WAL. Until the WAL opens again, every call on the database fails. A connection that no one takes keeps it stopped: a `sql.Conn` or `sql.Tx` the program keeps open, or the idle connections of another `sql.DB` of the same file that gets no calls. `SetConnMaxIdleTime` lets `database/sql` close such idle connections. On windows SQLite's own behavior is kept.

Another process is not stopped. One that has the database open when the sync fails goes on as with SQLite's own VFS: the frames that may not be on disk stay in the WAL, and it may still copy them into the database. This process stays stopped as long as the other has the database open. The same holds for a process that opens the database after a cut failed and this process closed it. So the protection is whole only for a database that one process opens.

On linux and darwin, a failed sync of the database in WAL mode stops the WAL in the same way, with nothing to cut. A checkpoint that an open read holds back copies some frames into the database without syncing it, and from then on reads take those pages from the database, not from the WAL. When a later sync of the database fails, the kernel may drop those pages too, and the next sync succeeds. With SQLite's own VFS, the next checkpoint then counts every frame as copied, the next commit starts the WAL over on top of them, and a write told committed is gone: reads find the rows as they were before it, or a damaged database. Stopped, the WAL keeps every frame. When it opens again, the next connection builds the WAL index from the frames on disk, with none counted as copied, and its checkpoint copies every frame again. So nothing told committed is lost, with `synchronous` FULL or NORMAL. Until the WAL opens again, calls on the database fail as above, and another process is not stopped. On windows SQLite's own behavior is kept here too.

The pages that such a checkpoint copies into the database go to the disk when the kernel writes them in the background, and whether that worked is known only at the next sync of the database. If that write fails and the kernel drops the pages, reads of this process may find the old content until then. The driver stops the database at the sync that reports the error, as PostgreSQL does.

## When a sync of the rollback journal fails

In the rollback journal modes (`DELETE`, `TRUNCATE`, `PERSIST`), a commit syncs the journal before it writes the database. When that sync fails, SQLite rolls the transaction back by reading the journal and putting each page it finds back into its cache. If the kernel dropped pages the sync could not write, the journal reads back without them, and SQLite's own VFS lets two things happen:

- Without the header or the pages, SQLite finds nothing to restore, takes the rollback as done and keeps the pages of the failed transaction in its cache. The next commit writes them to the database: a write that was told failed is there after all, and when it made the file longer, the connection reads a malformed database until it closes.
- A journal that persists (`PERSIST`) still holds the journal of an earlier transaction past the end of the current one, and SQLite zeroes the first byte of the old header there. Without that byte, the rollback goes on into the old journal and undoes pages of a transaction that was committed.

So on linux and darwin, the first failed sync of a rollback journal cuts it and stops the open file of it:

- The journal is cut at the first byte written since its last good sync. What is left is all that must be undone: SQLite writes a page to the database only after a good sync of the journal that holds it, so the part cut covers no page of the database.
- Every read, write, truncate and sync of that open file then fails, and so does asking for its size. The rollback fails, and SQLite drops its whole cache, as after any I/O error it cannot undo.
- SQLite then closes the journal and, at the next statement, rolls back what is left of it as after a crash.
- With `locking_mode=EXCLUSIVE` SQLite keeps the journal open, so `database/sql` drops the connection when it takes it from its pool or gives it back (`IsValid`), and the next connection rolls the journal back.

The cost: the write whose sync failed returns an error, and the next ones go on. A `sql.Conn` or `sql.Tx` the program keeps open on a connection with `locking_mode=EXCLUSIVE` fails every call until it is closed. The cut may not reach the disk either, so a power loss before the next statement can bring back what was cut, as it can any write that was not synced. When the cut itself fails, the journal does not open again in the process until the cut is made: each open tries it again, and every call on the database fails meanwhile. A journal that another process wrote or replaced since opens as it is, and another process is never stopped. On windows SQLite's own behavior is kept.

An error from a commit does not always mean the write is absent. The last step of a commit ends the journal, after the database was written and synced, and syncs it again in three cases: `journal_mode=PERSIST`, `journal_mode=DELETE` with `locking_mode=EXCLUSIVE`, and `journal_mode=TRUNCATE` with `synchronous=FULL`. When that sync fails the commit returns an error, and the write is there. A transaction over several databases (`ATTACH`) returns no error then, as SQLite takes it as committed once the journal that ties the databases together is deleted.

## After out of memory, an I/O error or a full disk

When a statement runs out of memory, fails to read or write a file or finds the disk full, SQLite rolls the whole transaction back at once, unless it can undo the statement alone. It does so too when the statement that failed is one an extension runs inside a statement of the program, which is still running. FTS5 reads its count of rows with such a statement as it inserts. When that read fails, the rollback comes first, and FTS5 then marks the count it failed to read (zero) as read. The next insert of the connection into that table writes the count to the file, and the index no longer matches the table: `PRAGMA integrity_check` reports a malformed inverted index. This is SQLite 3.54.1 as released, and the driver does not edit SQLite's C.

So a connection on which a statement gave `SQLITE_NOMEM`, `SQLITE_IOERR` or `SQLITE_FULL`, with any extended code, as it was prepared or as it ran, is given no more statements:

- `database/sql` drops it when it takes it from its pool or gives it back (`IsValid`). The connection opened in its place reads everything from the file.
- A statement, a prepare or a transaction that reaches it anyway gets `driver.ErrBadConn` before it runs, so `database/sql` runs it on another connection. A later statement of an `Exec` of several gets an error of the driver instead: `database/sql` would run the whole `Exec` again, and the statements before it ran. The connection leads no batch of group commit.
- A transaction the error left open goes on to its end: SQLite then undid the one statement, as it does for any other error, so a program can make room after `SQLITE_FULL` and go on. The connection goes once the transaction is over.

The cost: each such error costs the pool one connection, and a `sql.Conn` the program keeps gets `driver.ErrBadConn` at its next call and is closed by `database/sql`. An interrupt (a context that ends) leaves no such state, and its connection stays. So does the connection of a checkpoint the driver runs itself that fails: it runs no statement.

## Group commit

Many goroutines that each write one row in autocommit mode each pay for a commit, and with one writer at a time in SQLite they wait for each other. The driver takes the autocommit DML of many callers, runs it as one transaction and commits once. The rules are in [AGENTS.md](../AGENTS.md#hard-constraints): only autocommit DML on the main database, a SAVEPOINT per statement, each caller its own result, and the call returns only after the commit.

How it works (`writer.go`): a statement that comes to the file's write lock while another connection holds it joins the file's queue instead of waiting. The connection that gives the lock back runs the queue on itself, up to 256 statements: `BEGIN IMMEDIATE`, then each statement between `SAVEPOINT` and `RELEASE`, then `COMMIT`, and only then does each caller get its result. A statement that fails keeps what SQLite kept of it, as it would alone (nothing, or the rows before the failure for `OR FAIL`), and its caller gets the error after the commit. A statement that leaves a deferred foreign key unresolved, one that failed too, is undone with `ROLLBACK TO`, and its caller gets the error its own `COMMIT` would have given. No statement runs twice. When a failure ends the whole transaction (an interrupt from a context that ended, an IO error, `ON CONFLICT ROLLBACK`), its caller gets that error, the statements that had run before it, those that failed too, get `SQLITE_ABORT_ROLLBACK` over it, and the statements after it, which never reached SQLite, go back to the queue. A Go function may act outside the database, which no rollback undoes, so a statement that called a Go function not marked `Innocuous` (scalar, aggregate or window) ends the batch: it commits right after it, and the statements after it wait for the next batch. A call of such a function marks the connection (`markEffects`), so it is found as it happens, also from a trigger. FTS5 writes the terms of an `INSERT` to its index only at the next `SAVEPOINT` or at `COMMIT`, so once a virtual table takes part in the transaction (`db->nVTrans`), each statement is followed by a `SAVEPOINT` and `RELEASE` of its own, inside its own `SAVEPOINT`: a failure to write the index (a broken index, a full disk) is then the statement's, as it would be alone, and not the next one's, and the statement is undone. Statements are sorted as they are prepared by an authorizer (`goClassify` in `engine/os.c`), which also sees the statements SQLite prepares meanwhile: R*Tree prepares writes of its shadow tables when a connection first uses one. What they do is not the statement's: they never mark it as a write of the main database. They may still make it unmergeable, which is only slower. The body of a trigger is coded in a `Parse` of its own too, whose `pToplevel` is its statement, and it counts: a `Parse` is nested when the statement at its top has a `pOuterParse`. A caller whose context is done before its turn gets the context's error and its statement never runs. After the batch the lock goes to whichever came first of the next connection that waits for it and the first statement of the queue, and when it goes to a statement, that statement runs on its own connection. The lock is handed on in the order they came, so a statement no batch can take (no connection that gives the lock back can run it: it belongs to another connector, or those connections changed themselves) still gets its turn. With no other writer a statement runs directly, so one writer pays nothing. Every rule, and who gets what error at each step, is in [group-commit.md](group-commit.md).

```mermaid
sequenceDiagram
    participant A as goroutine A
    participant B as goroutine B
    participant C as goroutine C
    participant L as the file's write lock
    A->>L: Exec INSERT: the lock is free, A takes it
    B->>L: Exec INSERT: the lock is held, B joins the queue
    C->>L: Exec UPDATE: C joins the queue
    Note over A: A's INSERT runs and commits
    L->>A: before giving the lock back, A takes the queue
    Note over A: BEGIN IMMEDIATE<br>SAVEPOINT, B's INSERT, RELEASE<br>SAVEPOINT, C's UPDATE, RELEASE<br>COMMIT
    A-->>B: B's error, LastInsertId, RowsAffected
    A-->>C: C's result
    Note over A,C: each call returns only after the COMMIT
```

Which statements may join: the driver installs an authorizer in C (`goClassify` in `engine/os.c`) that sees each statement as it is prepared. A statement joins only when it writes tables of the main database and touches nothing only its own connection has: no other schema (temp, attached), no write from a trigger (it may be a temporary trigger), no write to a table of a writable Go module, no read of a table of any Go module, no `last_insert_rowid()`, `changes()` or `total_changes()`, and nothing that is not DML. Only `Exec` merges. A statement in a transaction never does. A change of the schema can make a statement unmergeable after it was prepared (a new trigger, a table that became a Go table), and SQLite then prepares it again inside `sqlite3_step`, before it does anything. On a connection that runs a batch, the authorizer refuses that new program when it is no longer mergeable: the statement fails having done nothing and goes back to run on its caller's connection. A statement SQLite prepared again is sorted again before it next asks to merge.

Which connections may run each other's statements: only connections of one connector (the same DSN, so the same `_pragma` settings), and only while neither has changed itself since it opened. A connection changes itself with a PRAGMA that sets something, `ATTACH`, `DETACH` or a temporary table, view, index or trigger, and the authorizer marks it as the statement is prepared. A connection opened read-only, one whose DSN turns `defer_foreign_keys` on (SQLite turns it off at the end of each transaction, so connections of one DSN differ), and one in a read-only transaction never merge either, nor one with a query of a table not done: it keeps the snapshot it read, which another connection would not have. From then on the connection writes only on its own, with the file's write lock as before. A connection with any statement not done, also a query of no table such as `SELECT 1`, runs no statement for others: the context of its rows interrupts the connection when it ends, and SQLite keeps an interrupt until no statement of the connection runs, so it would stop the statements of the batch. Functions, aggregates, collations and virtual table modules written in Go are part of the connector: one made with options of its own (`NewConnector(dsn, opts...)`) has a key no other connector shares, and connectors made after the same `Register` calls share one. So the connection that runs a merged statement always has the functions its caller has.

One thing differs from running alone: a merged statement runs on another connection, so `changes()` and `total_changes()` on the caller's connection do not count it, and the connection that ran it counts it instead. `LastInsertId` and `RowsAffected` are right, and so is `last_insert_rowid()` on the caller's connection.

On an Apple M4 (WAL, `synchronous=NORMAL`, one autocommit `INSERT` per call, `bench/`), the time per insert:

| Writers | mattn (cgo) | this driver |
| --- | --- | --- |
| 1 | 6.1 µs | 6.2 µs |
| 8 | 6.7 µs | 3.1 µs |
| 64 | 9.6 µs | 1.2 µs |

More drivers and linux are in [benchmarks.md](benchmarks.md).

A prototype of it in application code, on mattn/go-sqlite3 (WAL, one writer goroutine taking whatever callers are waiting, up to 256), measured on an Apple M4:

| Writers | synchronous | One commit per write | Group commit | Gain |
| --- | --- | --- | --- | --- |
| 1 | NORMAL | 133k writes/s | 88k writes/s | 0.7x |
| 16 | NORMAL | 88k | 197k | 2.2x |
| 256 | NORMAL | 94k | 359k | 3.8x |
| 16 | FULL, fullfsync | 213 | 2.0k | 9.5x |
| 256 | FULL, fullfsync | 150 | 34.8k | 232x |

So it pays from about 16 concurrent writers up, most where a commit waits for the disk, and costs with one writer, where the queue only adds a hop: the driver must write directly when no one else is waiting. One commit per write is also unfair: some goroutines waited seconds and some got `SQLITE_BUSY`. The SAVEPOINT per statement halves the peak (it adds two calls per statement in the prototype). A failed constraint in SQLite already undoes only its own statement, so where the SAVEPOINT is really needed has yet to be shown. It stays all the same: safety comes before speed. Each run took 3 seconds once, and runs of the same setup differed by up to 90%, so read gains under 1.5x as noise.

## Replication

The `replica` package copies a database to S3-compatible storage as it changes. How to use it and what it guarantees is in [replication.md](replication.md). It has four parts:

| Package | Job |
| --- | --- |
| `internal/replhook` | What the driver gives the replicator and not its users: a file attached for replication, the driver's write lock of it, and a call each time a writer gives that lock back |
| `replica/internal/capture` | Copies each change of the database into a local staging folder as an LTX file, and runs the checkpoints |
| `replica/internal/s3` | The S3 client: SigV4, PUT, multipart upload, ranged GET, LIST, DELETE, conditional PUT. No dependencies |
| `replica` | The API: uploads, compaction, snapshots, retention, restore |

**Capture inside the driver.** Litestream follows a database from outside: it reads the WAL every second, holds a long read transaction so that no checkpoint runs past it, and works out from salts and the last page what other connections did. Its open bugs that lose or damage data come from that guessing (a transaction that never committed replicated, a WAL rewound by a power loss not seen, rows dropped after a checkpoint it did not run). Here the driver owns every connection to the file, so the replicator does not guess:

- An attached file gets no automatic checkpoints, and the PRAGMAs that would checkpoint or leave WAL mode give an error.
- The capturer reads the new frames of the WAL up to the last commit frame, checking salts and frame checksums as SQLite's recovery does, writes them as one LTX file, and syncs it before it counts as staged. Frames after the last commit are never read.
- Checkpoints run under the driver's write lock of the file, after the WAL is staged to its end, so no frame is copied into the database or written over before it is staged. Each time the WAL has grown by 4000 frames, the writer that gives the lock back stages and checkpoints, as SQLite's own automatic checkpoint runs in the writer that commits. Past the `_wal_limit` of that writer the checkpoint waits for readers, as [above](#a-limit-on-the-length-of-the-wal).
- A WAL that went on in a way the driver did not make (other salts, a shorter WAL, frames it never saw) means another process wrote: the capturer stages a full copy of the database and reports it.
- A snapshot takes the write lock only to stage the WAL and open a read transaction, then reads the pages without stopping writers.

**Upload from the staging folder.** Writes never wait for the store. Each LTX file is uploaded once, with `If-None-Match: *`, so a second replicator gets 412 and stops instead of writing over the first. At start the replicator reads where the replica ends and goes on only when the staged files go on from there. Staging has a limit: past it, staging stops, checkpoints go on, and a full copy follows once the store is back, so a store that is down does not make the disk or the WAL grow without end.

**Litestream's format.** The replica is LTX files (github.com/superfly/ltx) in Litestream's layout, so `litestream restore` is a second way back, and the tests check that it gives the same bytes. LTX files carry a checksum of the whole database before and after them, which Litestream leaves off and this replicator turns on: a restore checks the database after every file it applies, not only after the last.

**Left out on purpose.** Client-side encryption (`litestream restore` could not read the replica). Other storage than S3. Synchronous replication, where a commit returns once it is in the store: the driver already calls the replicator each time a writer gives the lock back, so it can come later, paid once per group commit batch. A fence that keeps a second machine out: S3 has none, see [replication.md](replication.md#one-replicator-per-replica).

## Queues

The `queue` package keeps a queue of messages in tables of the database. How to use it and what it guarantees is in [queue.md](queue.md). It is written against `database/sql` with SQL anyone could write, and gets one thing from the driver that its users do not (`internal/queuehook`): a signal for each database file, fired when a write marked for a queue ends.

- **The mark.** The queue adds a last argument of type `queuehook.Wake` to the statements that make a message ready (`Publish`, a handler that failed, a message given back, `Requeue`). The driver takes it off before the arguments are bound (`CheckNamedValue` returns `driver.ErrRemoveArgument`) and notes on the connection that a queue waits for this write. In group commit the mark goes with the request to the connection that runs it.
- **The signal.** A connection that gives the write lock back after a marked write fires the signal of the file. A `Consume` that found nothing waits for whichever comes first: the signal, the time the next message comes due, or a second (for a message published by another process). The signal belongs to the file and outlives its connections: it stays while a queue holds it or a connection of the file is open. A write that is not marked fires nothing, so the other writes of a program cost the same with a `Consume` waiting as without.
- **Taking a message.** `Consume` takes up to a batch of messages that are ready with one `UPDATE`, which holds them for a time and gives them a `token` (a number chosen at random for that take, which no other hold has). What the handler returns is written by the `id` of the row, its `token` and its state, so a result is written only while the message is still held for that take. A message whose hold ended is taken again by whichever `Consume` comes first. That `UPDATE`, `Publish` and the writes that end a handler are autocommit writes through `Exec`, so the writes of many goroutines share commits ([group commit](#group-commit)).
- **When another write ends the batch.** A write of the queue can be rolled back with its batch because another caller's statement failed in it, and is then answered `SQLITE_ABORT_ROLLBACK` ([group-commit.md](group-commit.md), rule 12). The queue does not pass that on. Each of its statements does the same whenever it runs, so it runs the statement again, in a transaction of its own. A transaction is in no batch, so no other caller can end it. A `PublishTx` in the caller's transaction is not run again: its error goes to the caller.

## Making the engine faster

The engine is slower than the same C built by clang: on an Apple M4, work inside the engine takes up to 1.47 times as long, and 1.21 times in the geometric mean (see [benchmarks.md](benchmarks.md#against-sqlite-in-c)). Part of it is the price of the route itself. liustack/beastjs, which compiles its C the same way, measured 11 to 13% for the same C with the same options, from arguments and results passed on the Go stack, address-taken locals on the shadow stack, and a few more instructions per call. Work to win some of it back follows what beastjs learned from the many routes it tried and left:

- **Nothing private to Go.** No `go:linkname` into the runtime, no reliance on how Go uses a register, nothing the Go team may change in a release. Each Go version would have to be checked again, and one could break the driver.
- **The engine stays on the goroutine stack.** Running it on a stack of its own, as cgo, wazero and purego do, would turn a fault in the C into the end of the whole process instead of a panic of one call.
- **No gain below the noise.** A change that saves less than where the code happens to land in memory moves a run (2 to 3%) is not taken, however clean.
- **The same bits on every target.** The math functions stay without fused multiply-add, so every platform gives the same result.
- **SQLite's C stays as released.** Changes go in the generator, `engine/libc` or the Go host.

beastjs keeps the same rules, with the reasons it learned them: [Making the engine faster](https://github.com/liustack/beastjs/blob/main/docs/internals/architecture.md#making-the-engine-faster). Before trying an idea, check the list of what beastjs tried and did not do: [What was tried and not done](https://github.com/liustack/beastjs/blob/main/docs/internals/performance.md#what-was-tried-and-not-done).

Where the time goes was measured for SQLite against the same C built natively, on the ten workloads of `bench/native/engine.sql`, before the two changes below. On darwin/arm64 the missing compiler builtins and the libc cost nothing: the 31% are the lowering to Go assembly. On linux/amd64 the builtins cost 6 points and musl's functions against glibc's 4 more, and the lowering 17.

- **Done.** `memcmp` compares eight bytes at a time: a workload of index lookups takes 15 to 18% less time. `strcspn` has a path of its own for two stop bytes: LIKE looks with it for the next place a match can start, a letter in its upper and its lower case. A LIKE that starts with `%` takes 9 to 17% less. Both are patches of musl in `engine/libc/patches/`, and both return what musl's return.
- **Done.** The C is compiled with a profile of training SQL, which says where the code of each function is hot: 6 to 10% less time over the ten workloads (see [The profile](#the-profile)).
- **Tried and not done.** SQLite's C built with the compiler builtins on: the engine got 3.7% slower on linux/amd64, although the native C gains 6% from them. A faster `sin`, `pow` and `log`: musl's take 6 to 8 ns more a call than glibc's, but another libm would have to give the same bits on every target.

### The profile

`make gen` compiles the C with a profile, `engine/pgo/profile.txt`: how often each branch of each function was taken while a program ran the SQL of `engine/pgo/train.sql`. The compiler uses it to lay out the code of a function. The blocks that run stay together in a straight line, the ones that do not are moved out of the way, and a value stays in a register where the code is hot.

On the ten workloads of `bench/native/engine.sql`, none of which the profile was trained on, the engine takes 6.3% less time on an Apple M4 and 9.9% less on linux/amd64 (the geometric mean), from 1% less for a large sort to 22% less for JSON on linux. None takes more, and each gives the same result.

Three decisions are kept from the profile, because what they cost depends on the data of the program, which a training cannot know:

- **What is inlined.** `make gen` compiles twice. The first time it compiles without the profile and writes down every call it inlined. The second time it compiles with the profile and inlines only calls it wrote down. Left to itself, the profile inlines more into the functions the training ran most, and the rest of the engine pays for it: beastjs measured 5 to 15% more time that way.
- **Size over speed.** With a profile the compiler makes the code the training ran little or never small instead of fast, and counts on a loop running as many turns as it did in the training. Both are turned off.
- **Where a loop counts for its polls.** The pass that adds the polls weighs each loop as it does without a profile.

Why it is safe: the profile changes where code is placed, not what it computes. The C, the options and the libc are the same, the post-link check holds every generated function to the compiler's code as before, and the tests are the same. A function whose branches and loops changed since the training is compiled without its profile.

What it costs: `make gen` takes about 80 seconds for a target instead of 50, the generated files are 10 to 13% larger and a binary about 5% larger. A path the training never ran looks to the compiler like one that never runs, and a program that runs it may pay a little for that. So the training runs every kind of work a program may do, and a check stops it when it runs less than 95% of the paths the ten workloads run (it runs all of them). With the profile, 17 small functions of the code that prepares a statement are no longer inlined at one of their call sites.

What the training runs, how the check works and how to train again: [engine/pgo/README.md](../engine/pgo/README.md). When to train again: [upstream.md](upstream.md#the-profile).

## Routes left out

- **cgo** (mattn/go-sqlite3): needs a C compiler for every build and every target, and cross-compiling is hard. Not having to do this is the reason for the project.
- **C translated to Go** (modernc.org/sqlite, made with ccgo): no cgo, but slower than cgo: 1.3 to 1.4 times as long as cgo on a point read and 1.7 to 2.3 times on a join (see [benchmarks.md](benchmarks.md)). beastjs went this way for QuickJS before and left it for the same reason.
- **WebAssembly** (ncruces/go-sqlite3): SQLite compiled to wasm, which wasm2go translates to Go. No cgo, but the C passes through a second machine model on its way to the CPU.
- **A shared library loaded with purego**: no single static binary, the SQLite version depends on the system, and each call costs more.
