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

### Transactions (`View` and `Update`)

`View` executes a lock-free read-only transaction pinned to a single committed snapshot. `Update` executes a serializable read-write transaction with read-your-own-writes visibility; buffered writes commit atomically when the callback returns `nil` and roll back on any non-nil error or panic. Both expose `Tx` and `TxBucket` with `Get`, `GetValue`, `Read`, `Put`, `PutValue`, `Delete`, `Scan`, `ScanPrefix`, `ScanBuckets`, and `Bucket`.

```go
// Read-write transaction (atomic commit on nil, rollback on error or panic):
err := store.Update(func(tx *kura.Tx) error {
	users := tx.Bucket("users")
	if err := users.Put([]byte("1"), []byte("alice")); err != nil {
		return err
	}
	// Read-your-own-writes works before commit:
	val, err := users.Get([]byte("1"))
	if err != nil {
		return err
	}
	fmt.Printf("staged user: %s\n", val)
	return nil
})

// Lock-free read-only snapshot transaction:
err = store.View(func(tx *kura.Tx) error {
	val, err := tx.Bucket("users").Get([]byte("1"))
	if err != nil {
		return err
	}
	fmt.Printf("committed user: %s\n", val)
	return nil
})
```

### Streaming Reads (`Read`)

`Read` provides a scoped `io.ReadSeeker` for streaming large values without loading them into memory (calling `Read` or `Seek` on an escaped reader fails with `kura.ErrReaderClosed`).

```go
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

## Benchmarks

Measured on `Apple M3` (`darwin/arm64`, `go1.27.3`) against [bbolt v1.5.0](https://github.com/etcd-io/bbolt/tree/v1.5.0), [LMDB (`lmdb-go v1.9.4`)](https://github.com/PowerDNS/lmdb-go/tree/v1.9.4), and [BadgerDB v4.9.6](https://github.com/dgraph-io/badger/tree/v4.9.6) (3-run medians):

| Workload | Kura (`SyncFull`) | Kura (`SyncNormal`) | bbolt | LMDB | BadgerDB |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **Point Read (32 B)** | **121.5 ns/op** (`1 alloc`) | *(same)* | 401.7 ns/op (`10 allocs`) | 867.6 ns/op (`2 allocs`) | 1,783 ns/op (`17 allocs`) |
| **Point Read (512 B)** | **178.2 ns/op** (`1 alloc`) | *(same)* | 466.4 ns/op (`10 allocs`) | 921.9 ns/op (`2 allocs`) | 2,014 ns/op (`17 allocs`) |
| **Concurrent Reads (8 goroutines)** | **8.38M reads/s** (`119 ns/op`) | *(same)* | 1.46M reads/s (`684 ns/op`) | 422K reads/s (`2,369 ns/op`) | 789K reads/s (`1,268 ns/op`) |
| **Range Scan (1,000 keys)** | **59.2 µs/op** (`16.9M keys/s`) | *(same)* | 66.4 µs/op (`15.1M keys/s`) | 103.0 µs/op (`9.7M keys/s`) | 368.7 µs/op (`2.7M keys/s`) |
| **Single-Key Write (durable)** | 8.11 ms/op (`123 ops/s`) | 49.9 µs/op (`20.0K ops/s`)\* | 8.08 ms/op (`124 ops/s`) | 4.11 ms/op (`244 ops/s`) | **24.8 µs/op** (`40.4K ops/s`)\* |
| **Batched Write (1,000 keys/tx)** | 12.22 ms/op (`81.8K keys/s`) | **0.24 ms/op** (`4.18M keys/s`)\* | 10.24 ms/op (`97.7K keys/s`) | 5.21 ms/op (`192K keys/s`) | 0.81 ms/op (`1.23M keys/s`)\* |

- **Reads & scans:** Warm 1,000,000-key dataset (4 B keys; 50% 32 B inline, 50% 512 B external) using caller-owned copies (`Get` / `Clone` / `ValueCopy`). Read paths are unaffected by `SyncMode`. Kura also offers zero-copy `View` / `*View` reads (`0 allocs/op`).
- **Durability parity (macOS):** Kura `SyncFull` (default) and `bbolt` (`NoSync: false`) each issue 2× `F_FULLFSYNC` barriers per commit; `LMDB` issues 1× `F_FULLFSYNC` + an `O_DSYNC` metapage; \*Kura `SyncNormal` (`syscall.Fsync`) and `BadgerDB` (`SyncWrites: true`, `msync(MS_SYNC)`) both omit `F_FULLFSYNC` volatile drive-cache flushes (OS-crash-safe durability). See [durability-parity.md](benchmarks/performance/durability-parity.md) for details.
- **Reproduce:** Third-party harnesses live in isolated modules under [`benchmarks/`](benchmarks/) (`bbolt.mod`, `lmdb.mod`, `badger.mod`) so root `go.mod` stays stdlib-only. Run Kura writes with `go test -run '^$' -bench '^BenchmarkKuraDurableWrites$' -benchmem -count=3 .`, reads with `go test -run '^$' -bench '^BenchmarkKuraReadPaths$/^Million$/^Mixed$/^(GetInline|GetExternal|Scan1000)$' -benchmem -count=3 .` and `go test -run '^$' -bench '^BenchmarkKuraConcurrentPointRead$/^8$' -benchmem -count=3 .`, and comparison engines with `-mod=readonly -modfile=benchmarks/<engine>.mod -tags=<engine>`.
