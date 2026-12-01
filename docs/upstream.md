---
summary: 'Where the code comes from (SQLite, musl, the generator of beastjs), at which versions, how to move to a new SQLite release, when to train the profile again, and which Go releases build the driver'
read_when:
  - Moving to a new SQLite release
  - Adding a function to engine/libc
  - Asked which version of SQLite the driver has
  - Moving to a new Go release, or asked which Go releases are supported
  - Asked when to train the profile again, or make gen prints a line that starts with "warning: profile:"
audience: users
---

# Upstream

English · [简体中文](upstream.zh-CN.md)

| Code | From | Version | Kept by |
| --- | --- | --- | --- |
| `engine/sqlite3.c`, `engine/sqlite3.h` | The SQLite amalgamation, https://sqlite.org/download.html | 3.54.1 | `engine/vendor.sh` and `engine/SQLITE.sha256` |
| `engine/libc/string/*.c` except `memcpy.c`, `engine/libc/math/*`, `engine/libc/internal/libm.h`, `engine/libc/COPYRIGHT`, with the patches of `engine/libc/patches/` (`libm.h`, and `memcmp.c` and `strcspn.c` for speed) | musl, https://git.musl-libc.org/cgit/musl | commit `7ada6dd` (2024-03-02) | `engine/libc/vendor.sh` and `engine/libc/MUSL.sha256` |
| `internal/goasm/gen/`, the headers of `engine/libc/`, `engine/libc/string/memcpy.c`, `engine/libc/math.c`, `engine/libc/patches/libm.h.patch`, `scripts/docs-list.sh` | github.com/liustack/beastjs | commit `2445c180` | Copied once, then changed here |

## A new SQLite release

1. Take the `PRODUCT` line of the amalgamation zip from https://sqlite.org/download.html. It gives the version, the path (with the year) and the SHA3-256.
2. Put them in `version`, `year` and `zip_sha3` at the top of `engine/vendor.sh`, and run it. It downloads the zip, checks it, copies `sqlite3.c` and `sqlite3.h` and writes `engine/SQLITE.sha256`. Put the SHA3-256 of the source zip of the same release (`sqlite-src-*.zip`) in `srcSHA3` of `scripts/fuzzdata.go`, and run it to get the release's fuzz cases ([testing.md](testing.md#sqlites-fuzz-cases)). Move `checkin` in `scripts/slt.sh` to the newest check-in of SQL Logic Test (https://sqlite.org/sqllogictest/timeline), which takes in each release of SQLite.
3. Read the release notes for changed compile options, and check `engine/sqlite.c`. `engine/os.c` uses three internals of SQLite. `sqlite3OomFault`: check that it still sets `mallocFailed` and that a statement still stops on it. `db->nVTrans`: check that it still counts the virtual tables of the open transaction. `db->pParse`, `pToplevel` and `pOuterParse` (goNested): check that a trigger body still links to its statement through `pToplevel`, and a statement prepared while another is prepared still links to it through `pOuterParse`. `bind` in `stmt.go` clears a statement SQLite prepared again, for a bug of 3.54.1 that SQLite check-in 836eec040f fixes: once the release has that check-in, the clear can go, and `TestStmtPreparedAgainFollowsArguments` must still pass.
4. Train the profile again (`engine/pgo/train.sh`, see [The profile](#the-profile)).
5. Run `make gen` and the tests, and commit the C, the manifest, the profile and the generated files together.

### The profile

`make gen` compiles the C with `engine/pgo/profile.txt` ([architecture.md](architecture.md#the-profile)). A profile only says how often each branch ran, so an old one never gives wrong code: at worst the code is laid out for counts that are no longer true. The profile holds a hash of the branches and loops of each function, and a function where those changed is compiled without its profile. A change inside them (a constant, an expression) keeps the profile. `make gen` prints how many functions the profile no longer fits (`profile engine/pgo/profile.txt: 3393 functions, 0 it no longer fits ...`), and warns when there are more than 30 or when `sqlite3VdbeExec`, the loop that runs every statement, is one of them.

Train again (`engine/pgo/train.sh`, then `make gen` for both targets) with every new SQLite release, after a change to the compile options of `engine/sqlite.c` or to `engine/os.c`, and when `make gen` gives that warning. A change to `engine/libc` needs it only for the function that changed. When the check of the training fails after a new release, see [engine/pgo/README.md](../engine/pgo/README.md#the-check).

## A new libc function

SQLite may call a new libc function after an upgrade. Take it from musl at the same commit: add it to the list in `engine/libc/vendor.sh`, run the script with a musl checkout at that commit, and declare the function in the header where C has it.

## Moving to a new Go

The Go assembly of `internal/csqlite` was made with Go 1.27.2 and is checked with Go 1.26 and 1.27. `go.mod` asks for 1.26.6 or later, and a newer Go stops the build with the error of `internal/goversion` (its file `newer.go` has the build line `go1.28 && !sqlite_anygo`), since the assembly was never checked with it. `-tags sqlite_anygo` builds anyway. The assembly depends on things of Go that the Go 1 promise does not cover:

- The stack check at the start of every function that is not NOSPLIT: a compare of the stack pointer with `g.stackguard0` (offset 16 of `g`, in R14 on amd64 and X28 on arm64), and a call of `runtime.morestack_noctxt.abi0` (`internal/goasm/gen/verify_insn.go`, `arm64_verify.go`).
- Which leaves the Go assembler marks NOSPLIT by itself: a function that calls nothing and whose frame is under 128 bytes. The generator writes that list down, and the post-link check fails when the assembler marks other functions (`internal/goasm/gen/nosplit.go`).

Every function that calls has a stack check. The only functions without one are leaves: `memcpy`, `memmove` and `memset`, which take their arguments in registers, and the ones the assembler marks. A fault in such a leaf has the room that the stack check of its caller left, as a fault in a leaf of any Go program has, so the generator assumes no number of the runtime for it.

To move to a newer Go, with it:

1. Run the tests with the gate turned off, then `make check-gen` (its post-link check builds with `sqlite_anygo` and holds every generated function to the shape above in a binary the new Go linked) and `make test-gen`. `make check` cannot be used here, since a `-tags` on the command line takes the place of the one in `GOFLAGS`.

   ```sh
   go vet -asmdecl=false -tags sqlite_anygo ./...
   go test -count=1 -tags sqlite_anygo ./...
   go test -race -count=1 -tags sqlite_anygo . ./internal/vfs ./internal/csqlite
   make check-gen test-gen
   ```

2. If one fails, read the stack check and the NOSPLIT rule of the assembler in the source of the new release, and change the generator only for what you read there.
3. When all pass, move the build line of `internal/goversion/newer.go` to the next version and the name in it to the version you checked, and write the new range here, in the README (both languages), in AGENTS.md and in the `go-version` of `.github/workflows/test.yml`. `TestNewerGoStops` checks that the line and the name agree.

The lowest Go is 1.26.6, the `go` line of `go.mod`. Before 1.26.6, when a goroutine's stack was copied, the frame of a function into which Go injected a call (as it injects `sigpanic` into a generated function that faulted) kept a frame pointer into the old stack, which the execution tracer and the block and mutex profiles may follow (`adjustframe` in `runtime/stack.go`). On Go 1.26, `database/sql` has no `RowsColumnScanner`, so `Scan` reads a row through `Next` and allocates more (`scan_go127.go` is built only on Go 1.27). The results are the same.

`scripts/go-versions.sh` runs the tests with the lowest Go and the newest patch release of each minor version up to the one `internal/goversion` stops. The weekly workflow `go-latest` runs it on every target, and runs the tests on the newest stable Go with `sqlite_anygo`, to warn early of a release that breaks the assembly in a way the tests see.
