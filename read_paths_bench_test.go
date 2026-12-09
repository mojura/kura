package kura

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/mojura/kura/internal/tree"
)

const (
	benchmarkGetInline = iota
	benchmarkGetExternal
	benchmarkGetMiss
)

// BenchmarkKuraReadPaths isolates verified point reads and scans by value layout.
func BenchmarkKuraReadPaths(b *testing.B) {
	benchmarkReadPaths(b, openKuraBenchmark)
}

// BenchmarkKuraViewReadPaths measures zero-copy Store.View and Cursor KeyView/ValueView paths.
func BenchmarkKuraViewReadPaths(b *testing.B) {
	for _, size := range []struct {
		name string
		keys int
	}{{"Small", benchmarkBatchSize}, {"Million", benchmarkKeyCount}} {
		b.Run(size.name, func(b *testing.B) {
			for _, layout := range []string{"Mixed", "Inline", "External"} {
				b.Run(layout, func(b *testing.B) {
					var (
						d = makeReadBenchmarkDataset(size.keys, layout)
						s = populateReadBenchmark(b, d, openKuraBenchmark).(*kuraBenchmarkStore)
					)

					if layout == "Mixed" {
						b.Run("GetInline", func(b *testing.B) { benchmarkKuraView(b, d, s.Store, benchmarkGetInline) })
						b.Run("GetExternal", func(b *testing.B) { benchmarkKuraView(b, d, s.Store, benchmarkGetExternal) })
						b.Run("GetMiss", func(b *testing.B) { benchmarkKuraView(b, d, s.Store, benchmarkGetMiss) })
					}

					b.Run("Scan100", func(b *testing.B) { benchmarkKuraViewScan(b, d, s.Store, 100) })
					b.Run("Scan1000", func(b *testing.B) { benchmarkKuraViewScan(b, d, s.Store, 1_000) })
				})
			}
		})
	}
}

// BenchmarkKuraViewPoint measures 65,536 zero-copy Store.View point reads on 1M keys.
func BenchmarkKuraViewPoint(b *testing.B) {
	b.StopTimer()
	var (
		d = makeBenchmarkDataset(false)
		s = populateReadBenchmark(b, d, openKuraBenchmark).(*kuraBenchmarkStore)
	)

	rng := rand.New(rand.NewSource(benchmarkSeed))
	var points = make([]int, benchmarkPointCount)
	for i := range points {
		points[i] = rng.Intn(benchmarkKeyCount)
	}

	var latencies = make([]time.Duration, len(points))
	b.ResetTimer()
	b.StartTimer()
	for range b.N {
		for i, key := range points {
			var (
				query = d.mutations[key].Key
				want  = d.value(key)
			)

			var stackBuf [bucketKeyStackSize]byte
			start := time.Now()
			err := s.viewRaw(joinPrefix(&stackBuf, rootBucketPrefix, query), func(value []byte) error {
				if !bytes.Equal(value, want) {
					return fmt.Errorf("view key %d: length %d", key, len(value))
				}

				return nil
			})
			latencies[i] = time.Since(start)
			if err != nil {
				b.Fatalf("view key %d: %v", key, err)
			}
		}
	}

	b.StopTimer()
	slices.Sort(latencies)
	b.ReportMetric(float64(latencies[(len(latencies)*50+99)/100-1].Nanoseconds()), "p50-ns")
	b.ReportMetric(float64(latencies[(len(latencies)*99+99)/100-1].Nanoseconds()), "p99-ns")
}

// BenchmarkShuffledReads measures scans after shuffled inserts or updates.
func BenchmarkShuffledReads(b *testing.B) {
	var d = makeBenchmarkDataset(false)
	var shuffled = d
	shuffled.mutations = slices.Clone(d.mutations)
	rng := rand.New(rand.NewSource(benchmarkSeed))
	rng.Shuffle(len(shuffled.mutations), func(i, j int) {
		shuffled.mutations[i], shuffled.mutations[j] = shuffled.mutations[j], shuffled.mutations[i]
	})
	b.Run("Insert", func(b *testing.B) {
		var s = populateReadBenchmark(b, shuffled, openKuraBenchmark)
		b.Run("Scan1000", func(b *testing.B) { benchmarkScanPath(b, d, s, 1_000) })
	})
	b.Run("Update", func(b *testing.B) {
		var s = populateReadBenchmark(b, d, openKuraBenchmark)
		shuffled.populate(b, s)
		b.Run("Scan1000", func(b *testing.B) { benchmarkScanPath(b, d, s, 1_000) })
	})
}

func benchmarkReadPaths(b *testing.B, open benchmarkOpener) {
	for _, size := range []struct {
		name string
		keys int
	}{{"Small", benchmarkBatchSize}, {"Million", benchmarkKeyCount}} {
		b.Run(size.name, func(b *testing.B) {
			for _, layout := range []string{"Mixed", "Inline", "External"} {
				b.Run(layout, func(b *testing.B) {
					var d = makeReadBenchmarkDataset(size.keys, layout)
					var s = populateReadBenchmark(b, d, open)
					if layout == "Mixed" {
						b.Run("GetInline", func(b *testing.B) { benchmarkGet(b, d, s, benchmarkGetInline) })
						b.Run("GetExternal", func(b *testing.B) { benchmarkGet(b, d, s, benchmarkGetExternal) })
						b.Run("GetMiss", func(b *testing.B) { benchmarkGet(b, d, s, benchmarkGetMiss) })
					}
					b.Run("Scan100", func(b *testing.B) { benchmarkScanPath(b, d, s, 100) })
					b.Run("Scan1000", func(b *testing.B) { benchmarkScanPath(b, d, s, 1_000) })
				})
			}
		})
	}
}

func makeReadBenchmarkDataset(size int, layout string) (d benchmarkDataset) {
	d.inline = bytes.Repeat([]byte{0x1f}, benchmarkInlineSize)
	d.external = bytes.Repeat([]byte{0x2f}, benchmarkLogSize)
	switch layout {
	case "Inline":
		d.external = d.inline
	case "External":
		d.inline = d.external
	}

	d.mutations = make([]tree.Mutation, size)
	var keys = make([][benchmarkKeySize]byte, size)
	for i := range keys {
		binary.BigEndian.PutUint32(keys[i][:], uint32(i))
		d.mutations[i] = tree.Mutation{Key: keys[i][:], Value: d.value(i)}
	}

	return d
}

func populateReadBenchmark(b *testing.B, d benchmarkDataset, open benchmarkOpener) (s benchmarkStore) {
	b.Helper()
	s, err := open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			b.Error(closeErr)
		}
	})
	d.populate(b, s)
	return s
}

func benchmarkGet(b *testing.B, d benchmarkDataset, s benchmarkStore, kind int) {
	b.StopTimer()
	rng := rand.New(rand.NewSource(benchmarkSeed))
	var queries [benchmarkScanCount][]byte
	var values [benchmarkScanCount][]byte
	for i := range queries {
		var key = rng.Intn(len(d.mutations)/2) * 2
		if kind == benchmarkGetExternal {
			key++
		}

		queries[i] = d.mutations[key].Key
		if kind == benchmarkGetMiss {
			// A longer key with the same prefix is a miss inside the populated range.
			queries[i] = append(bytes.Clone(queries[i]), 0)
			continue
		}

		values[i] = d.value(key)
	}

	b.StartTimer()
	for i := 0; i < b.N; i++ {
		var q = i % len(queries)
		value, err := s.Get(queries[q])
		if kind == benchmarkGetMiss {
			if err != ErrNotFound || value != nil {
				b.Fatalf("get missing key %x: %x, %v", queries[q], value, err)
			}
			continue
		}
		if err != nil || !bytes.Equal(value, values[q]) {
			b.Fatalf("get key %x: length %d, error %v", queries[q], len(value), err)
		}
	}
}

func benchmarkScanStarts(size, width int) (starts [benchmarkScanCount]int) {
	rng := rand.New(rand.NewSource(benchmarkSeed))
	for i := range starts {
		starts[i] = rng.Intn(size - width + 1)
	}

	return starts
}

func benchmarkScanPath(b *testing.B, d benchmarkDataset, s benchmarkStore, width int) {
	b.StopTimer()
	var starts = benchmarkScanStarts(len(d.mutations), width)
	b.StartTimer()
	for i := 0; i < b.N; i++ {
		var start = starts[i%len(starts)]
		if err := d.scan(s, start, start+width); err != nil {
			b.Fatal(err)
		}
	}

	b.StopTimer()
	b.ReportMetric(float64(width)*float64(b.N)/b.Elapsed().Seconds(), "keys/s")
}

func benchmarkKuraView(b *testing.B, d benchmarkDataset, s *Store, kind int) {
	b.StopTimer()
	rng := rand.New(rand.NewSource(benchmarkSeed))
	var (
		queries [benchmarkScanCount][]byte
		values  [benchmarkScanCount][]byte
	)

	for i := range queries {
		var key = rng.Intn(len(d.mutations)/2) * 2
		if kind == benchmarkGetExternal {
			key++
		}

		queries[i] = d.mutations[key].Key
		if kind == benchmarkGetMiss {
			queries[i] = append(bytes.Clone(queries[i]), 0)
			continue
		}

		values[i] = d.value(key)
	}

	b.StartTimer()
	for i := 0; i < b.N; i++ {
		var (
			q    = i % len(queries)
			want = values[q]
		)

		var stackBuf [bucketKeyStackSize]byte
		err := s.viewRaw(joinPrefix(&stackBuf, rootBucketPrefix, queries[q]), func(value []byte) error {
			if !bytes.Equal(value, want) {
				return fmt.Errorf("view key %x: length %d", queries[q], len(value))
			}

			return nil
		})
		switch kind {
		case benchmarkGetMiss:
			if err != ErrNotFound {
				b.Fatalf("view missing key %x: %v", queries[q], err)
			}
		default:
			if err != nil {
				b.Fatalf("view key %x: %v", queries[q], err)
			}
		}
	}
}

func benchmarkKuraViewScan(b *testing.B, d benchmarkDataset, s *Store, width int) {
	b.StopTimer()
	var starts = benchmarkScanStarts(len(d.mutations), width)
	b.StartTimer()
	for i := 0; i < b.N; i++ {
		var start = starts[i%len(starts)]
		if err := verifyKuraViewScan(s, d, start, start+width); err != nil {
			b.Fatal(err)
		}
	}

	b.StopTimer()
	b.ReportMetric(float64(width)*float64(b.N)/b.Elapsed().Seconds(), "keys/s")
}

func verifyKuraViewScan(s *Store, d benchmarkDataset, start, end int) (err error) {
	var upper [benchmarkKeySize]byte
	binary.BigEndian.PutUint32(upper[:], uint32(end))

	var it *Cursor
	if it, err = s.Scan(d.mutations[start].Key, upper[:]); err != nil {
		return err
	}
	defer func() {
		if closeErr := it.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	var index = start
	for k, v := it.Next(); k != nil; k, v = it.Next() {
		if index >= end || !bytes.Equal(k, d.mutations[index].Key) || !bytes.Equal(v, d.value(index)) {
			return fmt.Errorf("unexpected view entry at key %d", index)
		}

		index++
	}

	if err = it.Err(); err != nil {
		return err
	}
	if index != end {
		return fmt.Errorf("read %d entries, want %d", index-start, end-start)
	}

	return nil
}
