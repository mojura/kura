# Kura

Kura is an embedded, crash-safe key-value store for Go backed by a copy-on-write B+ tree and an external append-only value log. It is written entirely with the Go standard library—with zero external dependencies and zero `unsafe` in production packages—and supports Linux and macOS.

## Features

- **Stdlib-only, zero `unsafe`:** Pure Go implementation across `kura` and all `internal/*` packages.
- **Crash-safe CoW B+ tree + external value log:** Keys and values up to 64 bytes live inline in B+ tree leaf pages; larger values are written to an append-only value log (`internal/valuelog`). Commits sync external values and index pages before atomically alternating a checksummed superblock.
- **Epoch-gated page recycling:** Readers pin snapshots lock-free across sharded read epochs, allowing superseded pages to be reclaimed safely once active readers finish.
- **Zero-copy and caller-owned reads:** Choose zero-allocation `View` / `KeyView` / `ValueView`, scoped `io.ReadSeeker` streaming via `Read`, or caller-owned byte slices via `Get` / `Key` / `Value`.
- **Automatic group commit & configurable durability:** A single background writer coalesces concurrent `Put` and `Delete` calls into atomic commits. `SyncMode` supports `SyncFull` (default), `SyncNormal`, and `SyncNone`.
- **Non-blocking online compaction:** `Compact()` rebuilds live entries into a new generation without pausing concurrent writes, applies deltas committed during the rebuild, and atomically swaps the manifest while keeping existing reader snapshots alive.

## Installation

```sh
go get github.com/mojura/kura
```

## Usage

### Opening a Store

`NewStore` opens or creates a store directory under an existing parent with default options (`SyncFull`, checksum verification disabled on hot reads and enabled during compaction). Use `NewStoreWithOptions` to customize `Options`. Each directory may be opened by one `Store` at a time.

```go
package main

import (
	"errors"
	"fmt"
	"log"

	"github.com/mojura/kura"
)

func main() {
	store, err := kura.NewStoreWithOptions("./data", kura.Options{
		SyncMode:            kura.SyncFull, // Default: F_FULLFSYNC on macOS, fdatasync on Linux
		VerifyValueChecksum: true,          // Verify CRC32C on Get/View/Read/Iterator reads
	})
	if err != nil {
		log.Fatal(err)
	}
	defer store.Close()

	// Basic Put, Get, Delete
	if err := store.Put([]byte("alpha"), []byte("first")); err != nil {
		log.Fatal(err)
	}

	val, err := store.Get([]byte("alpha"))
	if errors.Is(err, kura.ErrNotFound) {
		fmt.Println("key not found")
	} else if err != nil {
		log.Fatal(err)
	} else {
		fmt.Printf("alpha = %s\n", val)
	}

	if err := store.Delete([]byte("alpha")); err != nil {
		log.Fatal(err)
	}
}
```

Keys may contain up to 1,971 bytes (including the empty key). `Get`, `View`, and `Read` return `kura.ErrNotFound` when a key is absent; `Delete` succeeds if the key is already absent. `Store` methods are safe for concurrent use, and concurrent `Put` / `Delete` calls are automatically grouped into atomic commits by the writer queue.

### Atomic Batches (`Batch` and `Apply`)

Use `NewBatch` and `Store.Apply` to commit multiple `Put` and `Delete` operations atomically in a single snapshot. Operations are validated upfront before any mutation is applied, and a `Batch` may be reused after `Apply` returns via `Reset()`:

```go
batch := kura.NewBatch()
batch.Put([]byte("user:1"), []byte("alice"))
batch.Put([]byte("user:2"), []byte("bob"))
batch.Delete([]byte("user:0"))

if err := store.Apply(batch); err != nil {
	log.Fatal(err)
}
batch.Reset()
```

### Zero-Copy Reads (`View` and `Read`)

`View` passes a read-only value slice valid only for the duration of the callback—do not retain or mutate it after `fn` returns. `Read` provides a scoped `io.ReadSeeker` for streaming large values (calling `Read` or `Seek` on an escaped reader fails with `kura.ErrReaderClosed`).

```go
err := store.View([]byte("alpha"), func(val []byte) error {
	fmt.Printf("zero-copy value: %s\n", val)
	return nil
})

err = store.Read([]byte("large-blob"), func(r io.ReadSeeker) error {
	_, err := io.Copy(io.Discard, r)
	return err
})
```

### Range Scans (`Scan`, `ScanPrefix`, and `Iterator.Seek`)

`Scan(start, end)` captures a point-in-time snapshot and iterates in ascending byte order over `[start, end)` (a `nil` bound is unbounded), while `ScanPrefix(prefix)` scans all keys starting with `prefix`. Call `it.Seek(key)` to jump directly to the first entry with `key >= target` within the iterator's bounds. An `Iterator` releases its snapshot on exhaustion, error, or `Close()`—always `defer it.Close()` when stopping early, and use an iterator from a single goroutine.

```go
it, err := store.ScanPrefix([]byte("user:"))
if err != nil {
	log.Fatal(err)
}
defer it.Close()

for ok := it.Seek([]byte("user:2")); ok; ok = it.Next() {
	// Zero-copy views (valid until the next Next(), Seek(), or Close()):
	kView, vView := it.KeyView(), it.ValueView()
	_ = kView
	_ = vView

	// Or caller-owned copies safe to retain:
	fmt.Printf("%s = %s\n", it.Key(), it.Value())
}
if err := it.Err(); err != nil {
	log.Fatal(err)
}
```

### Durability Modes (`SyncMode`)

| Mode | Behavior |
| :--- | :--- |
| `kura.SyncFull` | **Default.** Full crash durability per commit (`F_FULLFSYNC` on macOS via `os.File.Sync`, `fdatasync` on Linux). |
| `kura.SyncNormal` | OS-crash-safe durability preserving strict write ordering (`syscall.Fsync` on macOS, `fdatasync` on Linux; matches SQLite `PRAGMA synchronous = NORMAL`). |
| `kura.SyncNone` | Skips per-commit fsyncs while preserving write ordering. Intended for ephemeral or bulk-load workloads. |

### Online Compaction

Updates and deletes leave superseded pages and external value-log records on disk. `Compact()` rewrites live records into a fresh index and value log without blocking concurrent writes during the rebuild, applies mutations committed in the meantime, and atomically swaps the manifest:

```go
if err := store.Compact(); err != nil {
	log.Fatal(err)
}
```

Existing readers and open `Iterator`s continue using their original snapshot until they finish and release it.

### Metrics and Hot Backups (`Stats` and `BackupToDir`)

`Stats()` returns a lock-free snapshot of committed transaction ID, index/value-log byte sizes, recyclable free index bytes, pinned generations, and completed compactions. `BackupToDir(dstDir)` writes a consistent, `SyncFull`-durable snapshot to an empty directory without blocking concurrent reads, writes, or compactions while unconditionally verifying value-log checksums:

```go
stats := store.Stats()
fmt.Printf("tx=%d index=%dB valuelog=%dB free=%dB pinned=%d compactions=%d\n",
	stats.TxID, stats.IndexBytes, stats.ValueLogBytes,
	stats.FreeIndexBytes, stats.PinnedGenerations, stats.Compactions)

if err := store.BackupToDir("./backup"); err != nil {
	log.Fatal(err)
}
```

## Architecture

- Root package (`kura`): `Store`, `Iterator`, snapshots, sharded read epochs, writer queue, and generation lifecycle.
- `internal/disk`: Index file I/O, alternating superblock recovery, and platform sync barriers.
- `internal/cache`: Page cache.
- `internal/tree`: Slotted page encoding, B+ tree cursor, and copy-on-write editor.
- `internal/valuelog`: External record framing, CRC32C verification, and append-only log reads/writes.

---

## Benchmarks (Kura vs. bbolt vs. LMDB)

All results below were measured on the same machine (`Apple M3`, `darwin/arm64`, `go1.27.2`) against [bbolt v1.5.0](https://github.com/etcd-io/bbolt/tree/v1.5.0) and [lmdb-go v1.9.4](https://github.com/PowerDNS/lmdb-go/tree/v1.9.4) (LMDB).

### Methodology

- **Dataset:** 1,000,000 4-byte big-endian keys; 50% 32-byte inline values and 50% 512-byte external values (`276,000,000` raw bytes).
- **Reads:** Warm store populated sequentially, 3-run medians with `-benchmem -benchtime=500ms -count=3` without clearing the OS page cache.
  - **Zero-copy:** Kura `View` / `KeyView` / `ValueView` vs. LMDB `RawRead` (in-memory/mmap slice valid only within the callback/transaction). `bbolt` does not expose a standalone zero-copy read API in this harness; its benchmark uses `db.View` with `bytes.Clone`.
  - **Caller-owned:** Kura `Get` / `Scan` (`Key()` + `Value()`) vs. `bbolt` (`bytes.Clone`) vs. LMDB `Copied` (`env.View`).
- **Writes:** 1,000,000 keys in batches of `4,096` into a fresh store, 3-run medians with `-benchtime=1x -count=3`.
- **Durability disclosure (macOS `darwin`):**
  - **Kura `SyncFull` (default)** calls `os.File.Sync()` (`fcntl(fd, F_FULLFSYNC)` via Go's runtime on `darwin`), executing **2 sequential `F_FULLFSYNC` barrier phases** per commit (`values.Sync()` and index page flush/sync concurrently, followed by superblock sync).
  - **`bbolt` (`v1.5.0`, `NoSync = false`)** calls `db.file.Sync()` twice sequentially per commit (`boltsync_unix.go` -> `os.File.Sync()` -> `F_FULLFSYNC`, once for data pages and once for the meta page), matching Kura `SyncFull`'s 2-barrier `F_FULLFSYNC` ceiling on Apple NVMe.
  - **`LMDB` (`lmdb-go v1.9.4`, `Flags = 0`)** defines `MDB_FDATASYNC(fd)` as `fcntl(fd, F_FULLFSYNC)` on `__APPLE__` (`lmdb/mdb.c:131-132`), issuing **1 `F_FULLFSYNC`** per commit for flushed data pages (`mdb_env_sync`, `mdb.c:2599`) followed by an `O_DSYNC` `pwrite` for the 64-byte metapage (`mdb_env_write_meta`, `mdb.c:3973`, `4310`, `444`) rather than a second `F_FULLFSYNC` (`msync` is only used under `MDB_WRITEMAP`, which also calls `MDB_FDATASYNC` when `MS_SYNC` is set). That 1-vs-2 `F_FULLFSYNC` barrier difference explains LMDB's ~2× sequential batch throughput over 2-barrier `F_FULLFSYNC` engines.
  - **Kura `SyncNormal`** calls `syscall.Fsync` directly without `F_FULLFSYNC`, preserving strict write+sync ordering (`OS`-crash-safe, matching POSIX `fsync()` / SQLite `PRAGMA synchronous = NORMAL`). See [durability-parity.md](benchmarks/performance/durability-parity.md) for full syscall citations and Stage 4 validation numbers.

### Point Reads & Range Scans (1M Keys, Mixed Workload)

#### Zero-Copy Read Path

| Operation | Kura (`View` / `*View`) | LMDB (`RawRead`) | Speedup vs. LMDB |
| :--- | :--- | :--- | :--- |
| `GetInline` (32 B) | **86.12 ns/op** (`0 B/op`, `0 allocs`) | 327.5 ns/op (`0 B/op`, `0 allocs`) | **3.80× faster** |
| `GetExternal` (512 B) | **124.2 ns/op** (`0 B/op`, `0 allocs`) | 347.3 ns/op (`0 B/op`, `0 allocs`) | **2.80× faster** |
| `GetMiss` | **82.03 ns/op** (`0 B/op`, `0 allocs`) | 359.1 ns/op (`36 B/op`, `2 allocs`) | **4.38× faster** |
| `Scan100` | **2,453 ns/op** (**40.76M keys/s**, `446 B/op`, `3 allocs`) | 5,537 ns/op (18.06M keys/s, `0 B/op`, `0 allocs`) | **2.26× faster** |
| `Scan1000` | **21,738 ns/op** (**46.00M keys/s**, `480 B/op`, `3 allocs`) | 55,993 ns/op (17.86M keys/s, `0 B/op`, `0 allocs`) | **2.58× faster** |

#### Caller-Owned Read Path

| Operation | Kura (`Get` / `Scan`) | bbolt (`View` + `Clone`) | LMDB (`Copied`) |
| :--- | :--- | :--- | :--- |
| `GetInline` (32 B) | **114.3 ns/op** (`32 B/op`, `1 alloc`) | 399.0 ns/op (`608 B/op`, `10 allocs`) | 870.1 ns/op (`96 B/op`, `2 allocs`) |
| `GetExternal` (512 B) | **166.1 ns/op** (`512 B/op`, `1 alloc`) | 452.2 ns/op (`1,088 B/op`, `10 allocs`) | 913.8 ns/op (`576 B/op`, `2 allocs`) |
| `GetMiss` | **83.37 ns/op** (`0 B/op`, `0 allocs`) | 385.8 ns/op (`576 B/op`, `9 allocs`) | 903.7 ns/op (`100 B/op`, `3 allocs`) |
| `Scan100` | **6,036 ns/op** (**16.57M keys/s**, `31,758 B/op`, `106 allocs`) | 6,316 ns/op (15.83M keys/s, `28,688 B/op`, `212 allocs`) | 10,618 ns/op (9.42M keys/s, `28,075 B/op`, `207 allocs`) |
| `Scan1000` | **57,067 ns/op** (**17.52M keys/s**, `312,592 B/op`, `1,006 allocs`) | 63,739 ns/op (15.69M keys/s, `280,688 B/op`, `2,012 allocs`) | 100,245 ns/op (9.98M keys/s, `276,456 B/op`, `2,007 allocs`) |

### Concurrent Point Reads (1M Keys, Mixed Workload)

| Goroutines | Kura `View` (zero-copy) | Kura `Get` (caller-owned) | LMDB `RawRead` (zero-copy) | LMDB `Copied` |
| :--- | :--- | :--- | :--- | :--- |
| **1** | **2.61M reads/s** (`383.3 ns/op`, `0 B/op`) | **2.17M reads/s** (`460.1 ns/op`, `270 B/op`) | 1.10M reads/s (`906.6 ns/op`, `0 B/op`) | 677K reads/s (`1,478 ns/op`, `334 B/op`) |
| **4** | **8.92M reads/s** (`112.1 ns/op`, `0 B/op`) | **6.85M reads/s** (`145.9 ns/op`, `270 B/op`) | 4.01M reads/s (`249.7 ns/op`, `0 B/op`) | 447K reads/s (`2,239 ns/op`, `334 B/op`) |
| **8** | **12.39M reads/s** (`80.69 ns/op`, `0 B/op`) | **9.07M reads/s** (`110.2 ns/op`, `270 B/op`) | 7.05M reads/s (`141.8 ns/op`, `0 B/op`) | 426K reads/s (`2,348 ns/op`, `334 B/op`) |

*(Note: `bbolt` does not include a concurrent point-read benchmark in this suite.)*

### 1M Durable Writes (Batch Size 4,096; 276 MB Raw Data)

| Workload | Engine / Durability | Throughput | Elapsed | Index Size (`index/raw`) | Value Log | Total Disk Size |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **SequentialWrite** | Kura (`SyncFull`, default, 2× `F_FULLFSYNC` phases) | **283,788 writes/s** | 3.52 s | 38.8 MB (`14.07%`) | 263.0 MB | 301.8 MB |
| **SequentialWrite** | Kura (`SyncNormal`, `syscall.Fsync`) | **6,366,377 writes/s** | 0.16 s | 38.8 MB (`14.07%`) | 263.0 MB | 301.8 MB |
| **SequentialWrite** | `bbolt` (2× `F_FULLFSYNC`) | 277,703 writes/s | 3.60 s | 588.8 MB (`213.3%`) | — | 588.8 MB |
| **SequentialWrite** | `LMDB` (1× `F_FULLFSYNC` + `O_DSYNC` meta) | 579,727 writes/s | 1.72 s | 293.1 MB (`106.2%`) | — | 293.1 MB |
| **RandomWrite** | Kura (`SyncFull`, default, 2× `F_FULLFSYNC` phases) | **170,277 writes/s** | 5.87 s | 244.2 MB (`88.47%`) | 263.0 MB | 507.2 MB |
| **RandomWrite** | Kura (`SyncNormal`, `syscall.Fsync`) | **461,935 writes/s** | 2.16 s | 244.2 MB (`88.47%`) | 263.0 MB | 507.2 MB |
| **RandomWrite** | `bbolt` (2× `F_FULLFSYNC`) | 51,895 writes/s | 19.27 s | 496.9 MB (`180.0%`) | — | 496.9 MB |
| **RandomWrite** | `LMDB` (1× `F_FULLFSYNC` + `O_DSYNC` meta) | 61,571 writes/s | 16.24 s | 548.3 MB (`198.7%`) | — | 548.3 MB |

Under strict `F_FULLFSYNC`, Kura `SyncFull` matches `bbolt` on `SequentialWrite` (2-barrier Apple NVMe `F_FULLFSYNC` ceiling) while achieving **2.8× faster `RandomWrite` than LMDB** and **3.3× faster `RandomWrite` than bbolt** thanks to its smaller CoW index footprint. With POSIX `fsync()` durability (`SyncNormal`), Kura reaches **6.37M writes/s** sequentially and **462K writes/s** randomly.

### Reproducing the Benchmarks

The comparison dependencies live in isolated alternate module files under `benchmarks/` so the root `go.mod` remains dependency-free. Run from the repository root with Go 1.25+:

```sh
# Kura reads (caller-owned + zero-copy) and concurrent point reads
go test -run '^$' -bench '^BenchmarkKura(View)?ReadPaths/Million/Mixed' -benchmem -benchtime=500ms -count=3 .
go test -run '^$' -bench '^BenchmarkKuraConcurrent(View)?PointRead$' -benchmem -benchtime=500ms -count=3 .

# Kura 1M writes (SyncFull default, SyncNormal, SyncNone)
go test -run '^$' -bench '^BenchmarkStoreMillionSyncMode/(SyncFull|SyncNormal)' -benchmem -benchtime=1x -count=3 .

# bbolt reads & 1M writes
go test -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -run '^$' \
  -bench '^BenchmarkBoltReadPaths/Million/Mixed' -benchmem -benchtime=500ms -count=3 .
go test -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -run '^$' \
  -bench '^BenchmarkBoltMillion/(SequentialWrite|RandomWrite)$' -benchmem -benchtime=1x -count=3 .

# LMDB reads, concurrent point reads, & 1M writes
go test -mod=readonly -modfile=benchmarks/lmdb.mod -tags=lmdb -run '^$' \
  -bench '^BenchmarkLMDB(Raw)?ReadPaths/Million/Mixed' -benchmem -benchtime=500ms -count=3 .
go test -mod=readonly -modfile=benchmarks/lmdb.mod -tags=lmdb -run '^$' \
  -bench '^BenchmarkLMDBConcurrentPointRead$' -benchmem -benchtime=500ms -count=3 .
go test -mod=readonly -modfile=benchmarks/lmdb.mod -tags=lmdb -run '^$' \
  -bench '^BenchmarkLMDBMillion/(SequentialWrite|RandomWrite)$' -benchmem -benchtime=1x -count=3 .
```
