# macOS Durability Parity & Syscall Audit (`HARDEN-04`)

This note records the verified macOS (`darwin/arm64`) sync syscall semantics for Kura, `bbolt` (`v1.5.0`), and `LMDB` (`github.com/PowerDNS/lmdb-go v1.9.4`), paired with 3-run median 1M write benchmarks and Stage 3 hot-path read sanity checks on `Apple M3` (`go1.27.2`).

## 1. Syscall Audit on macOS (`darwin`)

### Kura (`internal/disk/sync_darwin.go`, `internal/valuelog/sync_darwin.go`, `generation.go`)
- **`SyncFull` (default):** Calls `os.File.Sync()`, which invokes `fcntl(fd, F_FULLFSYNC)` in Go's stdlib (`internal/poll/fd_fsync_darwin.go:22-28`, falling back to `syscall.Fsync` only on `ENOTSUP`/`ENOTTY`/`EINVAL`). Each commit with external records executes **2 sequential `F_FULLFSYNC` barrier phases**: `generation.syncDataBarrier` (`generation.go:313-337`) runs `values.Sync()` and `StageCommitPages` concurrently, followed sequentially by `PublishCommit` (superblock write + sync).
- **`SyncNormal`:** Calls `syscall.Fsync(int(fd))` (`sync_darwin.go:16,31`) without `F_FULLFSYNC`, preserving strict write+sync ordering (`syncDataBarrier` before `PublishCommit`) with POSIX `fsync()` semantics (matching SQLite `PRAGMA synchronous = NORMAL`).
- **`SyncNone`:** Skips per-commit syncs while preserving write ordering.

### `bbolt v1.5.0` (`boltsync_unix.go`, `tx.go`)
- `boltsync_unix.go:1-8` (`//go:build !windows && !plan9 && !linux && !openbsd`) implements `fdatasync(db *DB)` by calling `db.file.Sync()` -> `fcntl(fd, F_FULLFSYNC)` on `darwin`.
- With default `NoSync = false`, `tx.go:568` and `tx.go:615` call `fdatasync(tx.db)` **twice sequentially per commit** (once after dirty data pages, once after the meta page).

### `LMDB` (`github.com/PowerDNS/lmdb-go@v1.9.4/lmdb/mdb.c`)
- `mdb.c:131-132`: Under `#if defined(__APPLE__)`, LMDB defines `#define MDB_FDATASYNC(fd) fcntl(fd, F_FULLFSYNC)`. (`fsync` is only assigned to `MDB_FDATASYNC` on non-Apple BSD/Android/Haiku at `mdb.c:134,137,140`, or Linux with `BROKEN_FDATASYNC && MDB_FSYNCONLY` at `mdb.c:2593-2597`.)
- `mdb.c:3740-3743` (`_mdb_txn_commit`): Executes `mdb_page_flush(txn, 0)`, then `mdb_env_sync(env, 0)`, then `mdb_env_write_meta(txn)`.
- `mdb.c:2577-2604` (`mdb_env_sync`):
  - Default flags (`0`, non-`MDB_WRITEMAP`, as used in `lmdb_bench_test.go:127`): line `2599` calls `MDB_FDATASYNC(env->me_fd)` -> **1 `fcntl(env->me_fd, F_FULLFSYNC)`** per commit for flushed data pages.
  - Under `MDB_WRITEMAP`: line `2586` calls `msync(...)`, and when `flags == MS_SYNC`, `#if defined(_WIN32) || defined(__APPLE__)` (`mdb.c:2588-2590`) also calls `MDB_FDATASYNC(env->me_fd)` -> `fcntl(fd, F_FULLFSYNC)`.
- `mdb.c:3973`, `4310`, `442-446` (`mdb_env_write_meta`): Writes the 64-byte metapage via `pwrite(env->me_mfd, ...)` where `me_mfd` is opened with `MDB_O_META = O_WRONLY | MDB_DSYNC | MDB_CLOEXEC` (`MDB_DSYNC` = `O_DSYNC`), avoiding a second `F_FULLFSYNC`.

### Physical Interpretation on Apple NVMe
Across 1,000,000 keys at batch size 4,096 (245 commits):
- Each `F_FULLFSYNC` hardware barrier takes ~7 ms on Apple M3 NVMe.
- **LMDB** pays **1** `F_FULLFSYNC` per commit (+ `O_DSYNC` metapage `pwrite`) -> `1.72 s` sequential.
- **`bbolt`** and **Kura `SyncFull`** each pay **2 sequential `F_FULLFSYNC` barrier phases** per commit -> `3.60 s` and `3.52 s` sequential, saturating at the Apple NVMe `F_FULLFSYNC` ceiling.
- **Kura `SyncNormal`** (`syscall.Fsync`) omits `F_FULLFSYNC` disk-cache flushes and reaches `0.16 s` (`6.37M writes/s`) sequential.
- On **`RandomWrite`**, Kura `SyncFull` (`170.3K writes/s`) outperforms both `LMDB` (`61.6K writes/s`) and `bbolt` (`51.9K writes/s`) because Kura's external value log keeps random index growth smaller (`244.2 MB` vs `548.3 MB` LMDB and `496.9 MB` `bbolt`).

## 2. Paired 1M Write Benchmarks (`-benchtime=1x -count=3`)

| Workload | Engine / Mode | Run 1 | Run 2 | Run 3 | Median | Disk Footprint |
| :--- | :--- | ---: | ---: | ---: | ---: | :--- |
| **SequentialWrite** | Kura `SyncFull` | 282,232/s (3.54 s) | 283,788/s (3.52 s) | 284,839/s (3.51 s) | **283,788/s (3.52 s)** | 301.8 MB (38.8 MB idx + 263.0 MB log) |
| **SequentialWrite** | Kura `SyncNormal` | 4,623,881/s (0.22 s) | 6,366,377/s (0.16 s) | 6,387,222/s (0.16 s) | **6,366,377/s (0.16 s)** | 301.8 MB (38.8 MB idx + 263.0 MB log) |
| **SequentialWrite** | `bbolt` (`NoSync=false`) | 275,690/s (3.63 s) | 278,853/s (3.59 s) | 277,703/s (3.60 s) | **277,703/s (3.60 s)** | 588.8 MB |
| **SequentialWrite** | `LMDB` (`Flags=0`) | 574,694/s (1.74 s) | 579,727/s (1.72 s) | 604,286/s (1.65 s) | **579,727/s (1.72 s)** | 293.1 MB |
| **RandomWrite** | Kura `SyncFull` | 169,907/s (5.89 s) | 170,277/s (5.87 s) | 171,935/s (5.82 s) | **170,277/s (5.87 s)** | 507.2 MB (244.2 MB idx + 263.0 MB log) |
| **RandomWrite** | Kura `SyncNormal` | 461,935/s (2.16 s) | 464,431/s (2.15 s) | 457,443/s (2.19 s) | **461,935/s (2.16 s)** | 507.2 MB (244.2 MB idx + 263.0 MB log) |
| **RandomWrite** | `bbolt` (`NoSync=false`) | 51,895/s (19.27 s) | 51,938/s (19.25 s) | 51,825/s (19.30 s) | **51,895/s (19.27 s)** | 496.9 MB |
| **RandomWrite** | `LMDB` (`Flags=0`) | 61,529/s (16.25 s) | 61,705/s (16.21 s) | 61,571/s (16.24 s) | **61,571/s (16.24 s)** | 548.3 MB |

## 3. Stage 3 Hot-Path Read Sanity Check (`-benchtime=500ms -count=3`)

| Benchmark | Median | Allocs |
| :--- | :--- | :--- |
| `BenchmarkKuraViewReadPaths/Million/Mixed/GetInline` | **87.42 ns/op** | `0 B/op`, `0 allocs/op` |
| `BenchmarkKuraViewReadPaths/Million/Mixed/GetExternal` | **125.2 ns/op** | `0 B/op`, `0 allocs/op` |
| `BenchmarkKuraViewReadPaths/Million/Mixed/GetMiss` | **80.28 ns/op** | `0 B/op`, `0 allocs/op` |
| `BenchmarkKuraViewReadPaths/Million/Mixed/Scan100` | **2,471 ns/op** (40.46M keys/s) | `446 B/op`, `3 allocs/op` |
| `BenchmarkKuraViewReadPaths/Million/Mixed/Scan1000` | **21,984 ns/op** (45.49M keys/s) | `480 B/op`, `3 allocs/op` |
| `BenchmarkKuraReadPaths/Million/Mixed/GetInline` | **114.1 ns/op** | `32 B/op`, `1 allocs/op` |
| `BenchmarkKuraReadPaths/Million/Mixed/GetExternal` | **171.4 ns/op** | `512 B/op`, `1 allocs/op` |
| `BenchmarkKuraReadPaths/Million/Mixed/GetMiss` | **85.97 ns/op** | `0 B/op`, `0 allocs/op` |
| `BenchmarkKuraReadPaths/Million/Mixed/Scan100` | **6,225 ns/op** (16.06M keys/s) | `31,758 B/op`, `106 allocs/op` |
| `BenchmarkKuraReadPaths/Million/Mixed/Scan1000` | **58,355 ns/op** (17.14M keys/s) | `312,592 B/op`, `1,006 allocs/op` |
| `BenchmarkKuraConcurrentViewPointRead` (`1` / `4` / `8`) | **2.36M / 8.05M / 11.55M reads/s** (`423.8 / 124.3 / 86.61 ns/op`) | `0 B/op`, `0 allocs/op` |
| `BenchmarkKuraConcurrentPointRead` (`1` / `4` / `8`) | **1.93M / 6.32M / 8.57M reads/s** (`518.4 / 158.2 / 116.6 ns/op`) | `270 B/op`, `1 allocs/op` |

## 4. Reproduction

```sh
go test -run '^$' -bench '^BenchmarkStoreMillionSyncMode/(SyncFull|SyncNormal)' -benchmem -benchtime=1x -count=3 .
go test -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -run '^$' -bench '^BenchmarkBoltMillion/(SequentialWrite|RandomWrite)$' -benchmem -benchtime=1x -count=3 .
go test -mod=readonly -modfile=benchmarks/lmdb.mod -tags=lmdb -run '^$' -bench '^BenchmarkLMDBMillion/(SequentialWrite|RandomWrite)$' -benchmem -benchtime=1x -count=3 .
go test -run '^$' -bench '^BenchmarkKura(View)?ReadPaths/Million/Mixed' -benchmem -benchtime=500ms -count=3 .
go test -run '^$' -bench '^BenchmarkKuraConcurrent(View)?PointRead$' -benchmem -benchtime=500ms -count=3 .
```

## 5. `PASS-1` Postmortem (`O_DSYNC` Superblock Experiment)

- **Darwin `O_DSYNC` semantics:** On Darwin XNU, `O_DSYNC` (`0x400000`) invokes `VNOP_FSYNC` (`fsync(2)` drive-submission only), **not** `F_FULLFSYNC` volatile drive-cache flush.
- **APFS 4 KiB superblock `pwrite` measurements:** `pwrite(O_DSYNC)` = `36.2 µs/op`, `pwrite+Fsync` = `32.1 µs/op`, `pwrite+F_BARRIERFSYNC` = `326.3 µs/op`, `pwrite+F_FULLFSYNC` = `4,272.5 µs/op`.
- **Decision:** `PASS-1` was rejected to preserve 100% `SyncFull` power-loss durability guarantees on macOS.
- **Linux note:** Potential Linux `O_DSYNC` single-syscall savings cannot be benchmarked on this macOS host.
