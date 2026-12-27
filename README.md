# Kura &emsp; [![GoDoc][GoDoc Badge]][GoDoc URL] [![Coverage][Coverage Badge]][Coverage URL] [![CI][CI Badge]][CI URL] [![Go Version][Go Version Badge]][Go Version URL] [![MIT licensed][License Badge]][License URL]

[GoDoc Badge]: https://pkg.go.dev/badge/github.com/mojura/kura
[GoDoc URL]: https://pkg.go.dev/github.com/mojura/kura
[Coverage Badge]: https://codecov.io/gh/mojura/kura/branch/main/graph/badge.svg
[Coverage URL]: https://codecov.io/gh/mojura/kura
[CI Badge]: https://github.com/mojura/kura/actions/workflows/ci.yml/badge.svg
[CI URL]: https://github.com/mojura/kura/actions/workflows/ci.yml
[Go Version Badge]: https://img.shields.io/badge/Go-1.27.3+-00ADD8?logo=go&logoColor=white
[Go Version URL]: go.mod
[License Badge]: https://img.shields.io/badge/license-MIT-blue.svg
[License URL]: https://github.com/mojura/kura/blob/main/LICENSE

![Kura billboard](billboard.webp)

Kura is an embedded, crash-safe key-value store for Go backed by a copy-on-write B+ tree and an external append-only value log. It is written in pure Go with zero `unsafe` in production packages—with [`enkodo`](https://github.com/mojura/enkodo) as its only module dependency—and supports Linux and macOS.

## Features

- **Pure Go, zero `unsafe`:** Pure Go implementation across `kura` and all `internal/*` packages with zero `unsafe` and a single dependency (`github.com/mojura/enkodo`).
- **Crash-safe CoW B+ tree + external value log:** Keys and values up to 64 bytes live inline in B+ tree leaf pages; larger values live in an append-only value log (`internal/valuelog`). Commits sync external values and index pages before atomically alternating a checksummed superblock.
- **Epoch-gated page recycling:** Readers pin snapshots lock-free across sharded read epochs, allowing superseded pages to be reclaimed safely once active readers finish.
- **Streaming I/O, zero-copy views, and typed values:** Stream large blobs directly to and from disk via `Write` (`io.Writer`) and `Read` (`io.ReadSeeker`), use zero-copy `Cursor.KeyView` / `ValueView`, decode zero-reflection `enkodo` types via `PutValue` / `GetValue` / `UnmarshalValue`, or copy caller-owned slices via `Get` / `Key` / `Value`.
- **Transactions and collision-safe buckets:** Lock-free snapshot `View` and serializable read-write `Update` transactions, alongside hierarchical `Bucket`, `BatchBucket`, and `TxBucket` keyspaces isolated from the root keyspace.
- **Automatic group commit & configurable durability:** A single background writer coalesces concurrent `Put` and `Delete` calls into atomic commits. `SyncMode` supports `SyncFull` (default), `SyncNormal`, and `SyncNone`.
- **Non-blocking online compaction & hot backups:** `Compact()` rebuilds live entries into a new generation without pausing concurrent writes, applies deltas committed during the rebuild, and atomically swaps the manifest while keeping existing reader snapshots alive. `BackupToDir()` writes consistent `SyncFull` backups online.

## Installation

```sh
go get github.com/mojura/kura
```

## Usage

### Opening a Store

`NewStore` opens or creates a store directory under an existing parent with default options (`SyncFull`, checksum verification disabled on hot reads and enabled during compaction). Use `NewStoreWithOptions` to customize `Options`. Each directory may be opened by one `Store` at a time (concurrent opens return `kura.ErrStoreLocked`).

```go
package main

import (
	"errors"
	"fmt"
	"log"

	"github.com/mojura/kura"
)

func main() {
	var (
		store *kura.Store
		val   []byte
		err   error
	)

	if store, err = kura.NewStore("./data"); err != nil {
		log.Fatal(err)
	}
	defer store.Close()

	// Basic Put, Get, Delete
	if err = store.Put([]byte("alpha"), []byte("first")); err != nil {
		log.Fatal(err)
	}

	val, err = store.Get([]byte("alpha"))
	switch {
	case errors.Is(err, kura.ErrNotFound):
		fmt.Println("key not found")
	case err != nil:
		log.Fatal(err)
	default:
		fmt.Printf("alpha = %s\n", val)
	}

	if err = store.Delete([]byte("alpha")); err != nil {
		log.Fatal(err)
	}
}
```

Framed keys may contain up to 1,971 bytes (up to 1,970 bytes for root `Store` keys, including the empty key; bucket keys share that limit with their encoded bucket path). `Get`, `GetValue`, and `Read` return `kura.ErrNotFound` when a key is absent; `Delete` succeeds if the key is already absent. `Store` methods are safe for concurrent use, and concurrent `Put` / `Delete` calls are automatically grouped into atomic commits by the writer queue.

### Streaming Writes and Reads (`Write` and `Read`)

`Write` provides a scoped `io.Writer` that streams large values directly into the external value log without buffering the full payload in memory. Payloads up to 64 bytes are buffered and stored inline in the B+ tree leaf; larger payloads stream straight to disk. If the callback returns an error or panics, no change is committed.

`Read` provides a scoped `io.ReadSeeker` for streaming large values back without loading them into memory. Both handles are invalidated when their callback returns (escaping a writer fails with `kura.ErrClosed`; escaping a reader fails with `kura.ErrReaderClosed`). `Write` is available on `Store` and `Bucket`; `Read` is available on `Store`, `Bucket`, `Tx`, and `TxBucket`.

```go
var err error
// Stream a large payload directly to disk without buffering it in memory:
err = store.Write([]byte("large-blob"), func(w io.Writer) (err error) {
	_, err = io.Copy(w, srcReader)
	return err
})

if err != nil {
	log.Fatal(err)
}

// Stream the value back via a scoped io.ReadSeeker:
err = store.Read([]byte("large-blob"), func(r io.ReadSeeker) (err error) {
	_, err = io.Copy(io.Discard, r)
	return err
})

if err != nil {
	log.Fatal(err)
}
```

### Buckets (`Bucket`, `BatchBucket`, `TxBucket`, and `ScanBuckets`)

`Bucket(name ...string)` creates a lightweight, collision-safe keyspace view on `Store`, `Batch`, `Tx`, or another bucket via nested chaining. Length-prefixed bucket framing keeps every bucket path collision-free regardless of key or bucket name contents, and isolates all buckets from the root `Store` keyspace.

`ScanBuckets` iterates direct non-empty child buckets (including buckets that only contain non-empty sub-buckets) in framed key order from a single snapshot using O(log N) seeks to skip bucket contents. `ScanBuckets` is available on `Store`, `Bucket`, `Tx`, and `TxBucket`.

```go
var (
	users = store.Bucket("users")
	roles = store.Bucket("tenant", "acme").Bucket("roles")
	err   error
)

if err = users.Put([]byte("1"), []byte("alice")); err != nil {
	log.Fatal(err)
}

if err = roles.Put([]byte("admin"), []byte("all")); err != nil {
	log.Fatal(err)
}

// Root Store keys are isolated from bucket keys:
_, err = store.Get([]byte("1")) // returns kura.ErrNotFound

// List direct non-empty top-level buckets:
err = store.ScanBuckets(func(name string, b *kura.Bucket) (err error) {
	fmt.Printf("bucket: %s\n", name)
	return nil
})

if err != nil {
	log.Fatal(err)
}
```

### Typed Values with `enkodo` (`PutValue`, `GetValue`, `UnmarshalValue`)

For structured data without reflection overhead, `PutValue` and `GetValue` encode and decode values implementing `enkodo.Encodee` and `enkodo.Decodee` using pooled `enkodo` encoders (`Store`, `Bucket`, `Tx`, `TxBucket`, plus `Batch.PutValue` and `BatchBucket.PutValue`). `GetValue` and `Cursor.UnmarshalValue` decode directly from the raw value view without copying it; passing a `nil` value or destination returns `kura.ErrNilValue`.

```go
type User struct {
	ID   uint64
	Name string
}

func (u *User) MarshalEnkodo(enc *enkodo.Encoder) (err error) {
	if err = enc.Uint64(u.ID); err != nil {
		return err
	}

	return enc.String(u.Name)
}

func (u *User) UnmarshalEnkodo(dec *enkodo.Decoder) (err error) {
	if u.ID, err = dec.Uint64(); err != nil {
		return err
	}

	u.Name, err = dec.String()
	return err
}

var (
	users = store.Bucket("users")
	out   User
	err   error
)

if err = users.PutValue([]byte("1"), &User{ID: 1, Name: "alice"}); err != nil {
	log.Fatal(err)
}

if err = users.GetValue([]byte("1"), &out); err != nil {
	log.Fatal(err)
}
```

### Atomic Batches (`Batch` and `Apply`)

Use `NewBatch` and `Store.Apply` to commit multiple `Put`, `PutValue`, and `Delete` operations atomically across root and `BatchBucket` keyspaces in a single snapshot. Operations are validated upfront before any mutation is applied, and a `Batch` may be reused after `Apply` returns via `Reset()`:

```go
batch := kura.NewBatch()
batch.Put([]byte("meta:version"), []byte("1"))
users := batch.Bucket("users")
users.Put([]byte("1"), []byte("alice"))
users.Put([]byte("2"), []byte("bob"))
users.Delete([]byte("0"))

if err := store.Apply(batch); err != nil {
	log.Fatal(err)
}

batch.Reset()
```

### Transactions (`View` and `Update`)

`View` executes a lock-free read-only transaction pinned to a single committed snapshot (writes return `kura.ErrTxNotWritable`). `Update` executes a serializable read-write transaction with read-your-own-writes visibility; buffered writes commit atomically when the callback returns `nil` and roll back on any non-nil error or panic.

Both expose `Tx` and `TxBucket` with `Writable`, `Bucket`, `Get`, `GetValue`, `Read`, `Put`, `PutValue`, `Delete`, `Scan`, `ScanPrefix`, and `ScanBuckets`. Using a `Tx`, `TxBucket`, or transaction `Cursor` after its callback returns fails with `kura.ErrTxClosed`.

```go
var err error

// Read-write transaction (atomic commit on nil, rollback on error or panic):
err = store.Update(func(tx *kura.Tx) (err error) {
	var (
		users = tx.Bucket("users")
		val   []byte
	)

	if err = users.Put([]byte("1"), []byte("alice")); err != nil {
		return err
	}

	// Read-your-own-writes works before commit:
	if val, err = users.Get([]byte("1")); err != nil {
		return err
	}

	fmt.Printf("staged user: %s\n", val)
	return nil
})

if err != nil {
	log.Fatal(err)
}

// Lock-free read-only snapshot transaction:
err = store.View(func(tx *kura.Tx) (err error) {
	var val []byte
	if val, err = tx.Bucket("users").Get([]byte("1")); err != nil {
		return err
	}
	fmt.Printf("committed user: %s\n", val)
	return nil
})
if err != nil {
	log.Fatal(err)
}
```

### Range Scans (`Scan`, `ScanPrefix`, and `Cursor.Seek`)

`Scan(start, end)` captures a point-in-time snapshot and scans in ascending or descending byte order over `[start, end)` (a `nil` bound is unbounded within that keyspace), while `ScanPrefix(prefix)` scans all keys starting with `prefix`. Call `c.Seek(key)` to jump directly to the first entry with `key >= target` within the cursor's bounds, or `c.Last()` and `c.Prev()` to scan in reverse.

A `Cursor` releases its snapshot on exhaustion, error, or `Close()`—always `defer c.Close()` when stopping early, and use a cursor from a single goroutine.

```go
var (
	c   *kura.Cursor
	err error
)

if c, err = store.Bucket("users").ScanPrefix([]byte("user:")); err != nil {
	log.Fatal(err)
}
defer c.Close()

for kView, vView := c.Seek([]byte("user:2")); kView != nil; kView, vView = c.Next() {
	// Zero-copy views (valid until the next First(), Last(), Seek(), Next(), Prev(), or Close()):
	_ = kView
	_ = vView

	// Decode enkodo values directly from ValueView():
	// var u User
	// err = c.UnmarshalValue(&u)

	// Or caller-owned copies safe to retain:
	fmt.Printf("%s = %s\n", c.Key(), c.Value())
}

if err = c.Err(); err != nil {
	log.Fatal(err)
}
```

### Durability Modes (`SyncMode`)

| Mode | Behavior |
| :--- | :--- |
| `kura.SyncFull` | **Default.** Full crash durability per commit (`F_FULLFSYNC` on macOS via `os.File.Sync`, `fdatasync` on Linux). |
| `kura.SyncNormal` | OS-crash-safe durability preserving strict write ordering (`syscall.Fsync` on macOS, `fdatasync` on Linux; matches SQLite `PRAGMA synchronous = NORMAL`). |
| `kura.SyncNone` | Skips per-commit fsyncs while preserving write ordering. Intended for ephemeral or bulk-load workloads. |

### Online Compaction (`Compact`)

Updates and deletes leave superseded pages and external value-log records on disk. `Compact()` rewrites live records into a fresh index and value log without blocking concurrent writes during the rebuild, applies mutations committed in the meantime, and atomically swaps the manifest:

```go
if err := store.Compact(); err != nil {
	log.Fatal(err)
}
```

Existing readers and open `Cursor`s continue using their original snapshot until they finish and release it.

Automatic compaction carries estimates of retired index pages and dead value-log bytes across restarts. The estimates travel with the committed root, without an extra sync or a startup scan. Opening a store does not itself request compaction. The next qualifying write uses the recovered estimates. The estimates never supply offsets to the allocator. `Stats().FreeIndexBytes` counts bytes on the in-memory free list and excludes recovered estimates. The allocator can skip short runs.

Applications can set `Options.AutoCompactHooks` to check available storage before an automatic copy and observe the result. The store copies the hooks at open. A refusal leaves committed writes intact and creates no replacement files. The next qualifying write may trigger another attempt. The check is advisory and reserves no space. Explicit `Compact` calls bypass the hooks.

`After` receives one result per attempt. Use `errors.Is` with `ErrAutoCompactDeferred` for a refusal or a change in eligibility, or with `ErrCompactionUncertain` when manifest publication requires reopening the store. The original error remains available. Callbacks run on the compactor outside writer locks. They must return promptly and must not start maintenance or close the same store.

Older writers clear these optional estimates. Missing or damaged estimates do not invalidate the root. Accounting resumes with new changes, so existing waste may be undercounted until the next compaction. An interrupted commit can leave orphaned tail pages outside the estimate.

For writes that reach the value log, Kura attempts to truncate an unfinished record if the stream callback fails. If `Tx.Write` finishes an external record and the transaction rolls back, Kura counts the record as dead in memory. That estimate survives a restart only after another root is published in the same generation.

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

- Root package (`kura`): `Store`, `Bucket`, `Batch`, `BatchBucket`, `Tx`, `TxBucket`, `Cursor`, snapshots, sharded read epochs, writer queue, and generation lifecycle.
- `internal/disk`: Index file I/O, alternating superblock recovery, and platform sync barriers.
- `internal/cache`: Page cache.
- `internal/tree`: Slotted page encoding, B+ tree iterator, and copy-on-write editor.
- `internal/valuelog`: External record framing, CRC32C verification, and append-only log reads/writes (including streaming writes).

---

## Benchmarks

Cross-engine results below are from **[KV-Shootout (`github.com/mojura/kv-shootout`)](https://github.com/mojura/kv-shootout)**, measured on `Apple M3` (`darwin/arm64`, `go1.27.3`) against [bbolt v1.5.0](https://github.com/etcd-io/bbolt/tree/v1.5.0), [LMDB (`lmdb-go v1.9.4`)](https://github.com/PowerDNS/lmdb-go/tree/v1.9.4), and [BadgerDB v4.9.6](https://github.com/dgraph-io/badger/tree/v4.9.6) (3-run medians):

| Workload | Kura (`SyncFull`) | Kura (`SyncNormal`) | bbolt | LMDB | BadgerDB |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **Point Read (32 B)** | **121.5 ns/op** (`1 alloc`) | *(same)* | 401.7 ns/op (`10 allocs`) | 867.6 ns/op (`2 allocs`) | 1,783 ns/op (`17 allocs`) |
| **Point Read (512 B)** | **178.2 ns/op** (`1 alloc`) | *(same)* | 466.4 ns/op (`10 allocs`) | 921.9 ns/op (`2 allocs`) | 2,014 ns/op (`17 allocs`) |
| **Concurrent Reads (8 goroutines)** | **8.38M reads/s** (`119 ns/op`) | *(same)* | 1.46M reads/s (`684 ns/op`) | 422K reads/s (`2,369 ns/op`) | 789K reads/s (`1,268 ns/op`) |
| **Range Scan (1,000 keys)** | **59.2 µs/op** (`16.9M keys/s`) | *(same)* | 66.4 µs/op (`15.1M keys/s`) | 103.0 µs/op (`9.7M keys/s`) | 368.7 µs/op (`2.7M keys/s`) |
| **Single-Key Write (durable)** | 8.11 ms/op (`123 ops/s`) | 49.9 µs/op (`20.0K ops/s`)\* | 8.08 ms/op (`124 ops/s`) | 4.11 ms/op (`244 ops/s`) | **24.8 µs/op** (`40.4K ops/s`)\* |
| **Batched Write (1,000 keys/tx)** | 12.22 ms/op (`81.8K keys/s`) | **0.24 ms/op** (`4.18M keys/s`)\* | 10.24 ms/op (`97.7K keys/s`) | 5.21 ms/op (`192K keys/s`) | 0.81 ms/op (`1.23M keys/s`)\* |

- **Reads & scans:** Warm 1,000,000-key dataset (4 B keys; 50% 32 B inline, 50% 512 B external) using caller-owned copies (`Get` / `Clone` / `ValueCopy`). Read paths are unaffected by `SyncMode`. Kura also offers zero-copy `Cursor.KeyView` / `Cursor.ValueView` reads (`0 allocs/op`) and zero-copy-raw decoding via `GetValue` / `UnmarshalValue`.
- **Durability parity (macOS):** Kura `SyncFull` (default) and `bbolt` (`NoSync: false`) each issue 2× `F_FULLFSYNC` barriers per commit; `LMDB` issues 1× `F_FULLFSYNC` + an `O_DSYNC` metapage; \*Kura `SyncNormal` (`syscall.Fsync`) and `BadgerDB` (`SyncWrites: true`, `msync(MS_SYNC)`) both omit `F_FULLFSYNC` volatile drive-cache flushes (OS-crash-safe durability). See [durability-parity.md](https://github.com/mojura/kv-shootout/blob/main/durability-parity.md) for full barrier-by-barrier details.
- **Verify or run on your own hardware/OS:** To reproduce or compare the full cross-engine suite on your machine, clone and run **[`mojura/kv-shootout`](https://github.com/mojura/kv-shootout)** (requires Cgo for LMDB):

  ```sh
  git clone https://github.com/mojura/kv-shootout.git && cd kv-shootout
  make test    # verify all engine adapters
  make bench   # run Kura, bbolt, LMDB, and BadgerDB benchmarks
  ```

- **Kura internal microbenchmarks:** Run Kura's native suite directly in this repository with `go test -bench=. ./...` (or `make bench` for `^BenchmarkKura` targets).
