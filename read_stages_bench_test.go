package kura

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/mojura/kura/internal/cache"
	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/tree"
)

// BenchmarkReadStages separates store reads from individual read-path costs.
func BenchmarkReadStages(b *testing.B) {
	var d = makeReadBenchmarkDataset(benchmarkKeyCount, "Mixed")
	var s = populateReadBenchmark(b, d, openKuraBenchmark).(*kuraBenchmarkStore)
	var view = s.live.Load()
	const width = 1_000
	b.Run("VerifiedScan", func(b *testing.B) { benchmarkScanPath(b, d, s, width) })
	b.Run("Cursor", func(b *testing.B) { benchmarkCursor(b, d, s.Store, width) })
	b.Run("Tree", func(b *testing.B) { benchmarkTree(b, d, view, width) })
	b.Run("Seek", func(b *testing.B) { benchmarkTree(b, d, view, 0) })
	b.Run("Snapshot", func(b *testing.B) { benchmarkSnapshot(b, s.Store) })
	b.Run("InlineValue", func(b *testing.B) { benchmarkReadValue(b, d, view, 0) })
	b.Run("ExternalValue", func(b *testing.B) { benchmarkReadValue(b, d, view, 1) })
	b.Run("CacheHit", func(b *testing.B) { benchmarkReadPage(b, view.generation.index, false) })
	b.Run("CacheMiss", func(b *testing.B) { benchmarkReadPage(b, view.generation.index, true) })
}

func benchmarkCursor(b *testing.B, d benchmarkDataset, s *Store, width int) {
	b.StopTimer()
	var starts = benchmarkScanStarts(len(d.mutations), width)
	var ends [benchmarkScanCount][benchmarkKeySize]byte
	for i, start := range starts {
		binary.BigEndian.PutUint32(ends[i][:], uint32(start+width))
	}

	b.StartTimer()
	for i := 0; i < b.N; i++ {
		var q = i % len(starts)
		c, err := s.Scan(d.mutations[starts[q]].Key, ends[q][:])
		if err != nil {
			b.Fatal(err)
		}
		var count int
		for k, _ := c.Next(); k != nil; k, _ = c.Next() {
			count++
		}

		if closeErr := c.Close(); closeErr != nil {
			b.Fatal(closeErr)
		}
		if err = c.Err(); err != nil || count != width {
			b.Fatalf("cursor yielded %d keys, want %d: %v", count, width, err)
		}
	}
}

func benchmarkTree(b *testing.B, d benchmarkDataset, view *snapshot, width int) {
	b.StopTimer()
	var starts = benchmarkScanStarts(len(d.mutations), max(1, width))
	var stackBuf [bucketKeyStackSize]byte
	b.StartTimer()
	for i := 0; i < b.N; i++ {
		var start = starts[i%len(starts)]
		var key = joinPrefix(&stackBuf, rootBucketPrefix, d.mutations[start].Key)
		it, err := tree.MakeIterator(view.generation.read, view.root, key)
		if err != nil {
			b.Fatal(err)
		}
		for range width {
			if _, found, nextErr := it.Next(); !found || nextErr != nil {
				b.Fatalf("advance tree iterator from %d: found %t, error %v", start, found, nextErr)
			}
		}
	}
}

func benchmarkSnapshot(b *testing.B, s *Store) {
	for range b.N {
		view, err := s.pin(0)
		if err != nil {
			b.Fatal(err)
		}
		if err = view.generation.release(0); err != nil {
			b.Fatal(err)
		}
	}
}

func benchmarkReadValue(b *testing.B, d benchmarkDataset, view *snapshot, parity int) {
	b.StopTimer()
	var starts = benchmarkScanStarts(len(d.mutations)/2, 1)
	var entries [benchmarkScanCount]tree.Entry
	for i, start := range starts {
		var key = frameBucketKey(rootBucketPrefix, d.mutations[start*2+parity].Key)
		entry, found, err := view.generation.read.Get(view.root, key)
		if err != nil || !found {
			b.Fatalf("resolve entry %x: found %t, error %v", key, found, err)
		}
		entries[i] = entry
	}

	var want = d.value(parity)
	b.StartTimer()
	for i := 0; i < b.N; i++ {
		value, err := view.generation.readValue(entries[i%len(entries)], false)
		if err != nil || !bytes.Equal(value, want) {
			b.Fatalf("materialize value: length %d, error %v", len(value), err)
		}
	}
}

func benchmarkReadPage(b *testing.B, index *disk.File, miss bool) {
	b.StopTimer()
	var pages = cache.NewCache(index.Read, 1)
	var offsets = [2]uint64{disk.DataStart, disk.DataStart}
	if miss {
		offsets[1] += disk.PageSize
	}
	for _, offset := range offsets {
		if _, err := pages.Read(offset); err != nil {
			b.Fatal(err)
		}
	}

	b.StartTimer()
	for i := 0; i < b.N; i++ {
		if _, err := pages.Read(offsets[i%len(offsets)]); err != nil {
			b.Fatal(err)
		}
	}
}
