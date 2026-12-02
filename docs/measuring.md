---
summary: 'How to time a change for speed across 16 code layouts so that where the code landed is not taken for the change: the layouts and their check, how to build, run and judge, how to read a result, and its limits'
read_when:
  - Timing a change to the engine, the generator or the driver against the code before it
  - Deciding whether a change of a few percent is real
  - Reading the output of positions judge or positions spread
  - Changing bench/positions or the layouts it builds
audience: developers
---

# Measuring a change across code layouts

Moving the engine by bytes that never run changes how fast the same code is. On a GCP machine (AMD EPYC 7B13), padding after the first engine function moved `Scan` by about 8%, in a period of 128 bytes, while `Point` did not move. So one build timed against another can show a change that is only a move, and a change of a few percent is judged here over 16 layouts of the code, never over one build.

The tool is `bench/cmd/positions`, linux/amd64 only. It sits beside `benchrun` and does not touch what `benchrun` publishes.

## The layouts

A layout moves the code without changing it. The engine is cut into four sections, and each layout puts bytes of NOP in front of each:

| section | what it holds | moves by |
| --- | --- | --- |
| engine | from the first engine function up to `sqlite3_step`: libc (`memcpy`), the page cache | shift 0 |
| vm | `sqlite3_step` to `sqlite3VdbeExec`: the loop of the virtual machine, `sqlite3_column_type`, `sqlite3_reset` | shift 0 + shift 1 |
| btree | after `sqlite3VdbeExec` to the last engine function: the btree, the record compare, the column readers, the pager, the WAL | the shifts before + front + shift 2 |
| go | the Go code after the engine: the driver, `database/sql` | all of them + shift 3 |

The NOPs of a shift go after the `RET` that ends a function, where they never run. The front is 0, 16, 32 or 48 bytes of NOP at the start of the body of `sqlite3VdbeExec`, which run once per call, so the body takes each 16-byte place in its 64-byte block. A layout is written `FRONT.S0.S1.S2.S3`, and `0.0.0.0.0` is the formal layout, the binary that ships: byte for byte what `go test -c -tags liustack` builds.

Go starts a function on 32 bytes, so a section moves by a multiple of 32 and takes 4 places in a block of 128 bytes. The 16 layouts (`Protocol` in `bench/positions/positions.go`) are an orthogonal array: each section takes each of its 4 places 4 times, the front each of its 4 values 4 times, and any two of the five take each of their 16 pairs once, so no place follows another. The body of `sqlite3VdbeExec` takes each 16-byte place of a 128-byte block twice, and each section lands in another 256 bytes of its 4 KiB page in each layout. `TestProtocolTables` checks all of it.

The sections were chosen from profiles of the benchmarks on linux/arm64: `sqlite3VdbeExec` and `sqlite3_column_type` take a third of `Scan`, the btree a third of the inserts with indexes and of `Aggregate`, the Go code after the engine up to 19%, and the engine section the page cache and `memcpy` of the inserts. The bounds are read from the formal binary, so a change that reorders the engine moves them with it.

## The check after linking

`positions build` builds the formal binary first and checks every other binary against it: every function up to the first engine function did not move, every other function moved by exactly the move of its section, the body of `sqlite3VdbeExec` sits `FRONT` bytes later in its function, and the engine's data moved by whole pages at most. A binary that did not land where its layout says fails the build. It writes `layouts.tsv` with one row per binary: its SHA-256, the place of the body and the move of each section.

## Running it

Build each side from its own checkout, with the engine generated, on cores that are not timing:

```sh
cd bench
go run ./cmd/positions build -side base -tree /path/to/base -out ~/bins
go run ./cmd/positions build -side new  -tree /path/to/new  -out ~/bins
```

Time them on one quiet core, with `TMPDIR` on a disk (the benchmarks write their databases there):

```sh
taskset -c 0 go run ./cmd/positions run -bin ~/bins -out ~/runs/x.jsonl -env GOMAXPROCS=1 -cpu 0 -sib -1 \
    -- -test.run '^$' -test.bench '^Benchmark(Scan|Point|Insert|InsertTx)$' -test.benchtime 1s
```

A block is every side at one layout, one after the other. The layouts come in a random order, the formal one 3 times a round, and in a block the sides run in a random order in an even round and in the reverse order in the next. Before each process the tool drops the cached pages of its binary and checks with `mincore` that none is left, so each process gets physical pages of its own. A block runs again whole, up to 3 times, when other work took over 5% of the timing core (or its sibling, with `-sib`) or the host stole over 1%. Every record keeps its start time, order, attempt and the load of the other cores. `x.jsonl.manifest.json` names the experiment: its plan, the SHA-256 of every binary, the command line, the folder and the environment. A run that goes on in the same file must match it, and more rounds can be added with `-round0`. A run is resumable: blocks already in the file do not run again.

Split long runs into rounds of at most 25 minutes with `-rounds 2 -round0 N`.

## Judging a change

```sh
go run ./cmd/positions judge -in ~/runs/x.jsonl -base base -new new -detail
```

The unit is the two blocks of one layout in rounds 2k and 2k+1, where the sides ran in opposite orders. Each block gives y = ln(new/base), and a unit their mean, in which the order of the sides cancels. The row that decides is `geomean`, the mean of the log ratios of every benchmark, so a scan of 100k rows and a point read have the same weight. Each benchmark has a row of its own, which says where a change acts.

- **The mean of the layouts decides.** Each layout has the same weight, and the interval comes from the spread of the layout means. A change smaller than the spread of the layouts is no change: its interval holds 0.
- **The formal layout is reported on its own.** It is what ships, but the next change to any engine function moves the code again. When it is slower and the mean of the layouts is not, the change met a bad place in this build, and the judge says so under the table.
- **Verdicts against delta** (`-delta`, 1% by default), with the 95% interval [lo, hi] of the mean of the layouts: faster when hi is below 0, slower when lo is above 0, no regression beyond delta when it holds 0 and hi is below delta, inconclusive when it reaches past delta. Only "no regression beyond delta" says a change does not cost what matters.
- **Complete first.** A run with a layout that has no usable unit gets no verdict. Run it again with a higher `-tries` in the same file.
- **Run SD and layout SD.** A layout SD well over the run SD says the change acts through where the code lands.
- **The winner of many tries.** Time the variant kept out of several again in a new file before quoting it.

`positions spread -in FILE -side SIDE -detail` reads one side alone: for each benchmark, the fastest and the slowest layout, the range between them, and where the formal layout sits. Use it to see how far a benchmark moves with the layout before reading a change of it.

After a change to the tool, the harness or the machine, run an A/A first (the binaries of one side copied under a second side name): it must say "no regression beyond delta" with an interval that holds 0.

## Limits

- **linux/amd64 only**, and a result holds for the machine it was measured on.
- **Functions keep their order and their distance within a section.** A real change can move two hot functions of one section apart, which no layout does.
- **The data never moves within its page.** The layouts move code. The engine's read-only data moves by whole pages, when the text before it grows past a page.
- **The 16 layouts are a fixed set, not a random sample.** The interval of the mean of the layouts treats them as a sample of the places a change can land, which nothing has shown.
- **Other cores share the L3 cache.** The disturbance check reads only the timing core (and its sibling). Time with the machine otherwise idle.
