# Kura

Kura is a disk-backed key-value store for Go. It uses a copy-on-write B+ tree with ordered snapshot scans and stores values larger than 64 bytes in a separate append-only log. The implementation uses the standard library and supports Linux and macOS.

```go
store, err := kura.NewStore("./data")
if err != nil {
    return err
}
defer store.Close()

if err := store.Put([]byte("alpha"), []byte("first")); err != nil {
    return err
}

entries, err := store.Scan([]byte("a"), []byte("b"))
if err != nil {
    return err
}
defer entries.Close()

for entries.Next() {
    fmt.Printf("%s = %s\n", entries.Key(), entries.Value())
}
return entries.Err()
```

`NewStore` opens a database directory or creates it under an existing parent. Each database can have one open store. Store methods support concurrent use, and each `Get` or `Scan` reads one committed root. `Get` returns `ErrNotFound` for a missing key. `Delete` succeeds when a key is already absent. Keys may contain up to 1,971 bytes, including the empty key.

Scans use byte order and an inclusive start and exclusive end. A nil bound is unbounded. An iterator holds its original snapshot across writes and store closure. Exhaustion and errors release that snapshot. Close the iterator when stopping early.

Successful writes are durable. A single writer groups concurrent requests during a one-millisecond window. Each batch syncs new external values when present, then syncs index pages before publishing and syncing an alternating checksummed superblock. On reopen, Kura selects the newest valid superblock.

Updates and deletes leave superseded pages and external records on disk. `Compact` queues behind accepted writes and pauses writes while rebuilding the live tree and value log. The rebuilt files temporarily need additional disk space. After an atomic manifest swap, Kura removes the old file pair. Readers can continue during compaction, and an open iterator keeps its original files available until it releases its snapshot. A failure syncing the manifest after the swap requires closing and reopening before writing again.

The root package manages the public store, snapshots, writer queue, and file generations. `internal/disk` owns index I/O and metadata recovery, `internal/cache` owns page caching, `internal/tree` owns page encoding and tree operations, and `internal/valuelog` owns external records.

## Million-key benchmarks

```sh
go test -run '^$' -bench '^BenchmarkStoreMillion$' -benchtime=1x -benchmem ./...
```

Each write benchmark inserts one million four-byte keys into a fresh store in sequential or shuffled order. Half contain 32-byte inline values and half contain 512-byte external values. A request submits up to 4,096 mutations through the durable writer queue. The benchmark reports writes per second and the index and value-log file sizes before compaction. Raw size counts the original key and value bytes.

The read benchmarks share a store populated in sequential order and use deterministic random queries. Each iteration times 65,536 point reads and reports p50 and p99 for `Get`, or runs 256 scans of 100 or 1,000 keys and reports scans and keys per second. Scans consume and verify the returned keys and values. Go's `/op` metrics describe a full workload iteration.
