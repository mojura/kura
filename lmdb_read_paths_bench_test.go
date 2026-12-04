//go:build lmdb

package kura

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/PowerDNS/lmdb-go/lmdb"
)

// BenchmarkLMDBReadPaths gives the verified read workloads a copied LMDB reference.
func BenchmarkLMDBReadPaths(b *testing.B) {
	benchmarkReadPaths(b, openLMDBBenchmark)
}

// BenchmarkLMDBDurableWrites measures durable single-key and 1,000-key commits on LMDB.
func BenchmarkLMDBDurableWrites(b *testing.B) {
	benchmarkDurableWrites(b, openLMDBBenchmark)
}

// BenchmarkLMDBRawReadPaths measures zero-copy, zero-alloc scoped LMDB reads via RawRead.
func BenchmarkLMDBRawReadPaths(b *testing.B) {
	for _, size := range []struct {
		name string
		keys int
	}{{"Small", benchmarkBatchSize}, {"Million", benchmarkKeyCount}} {
		b.Run(size.name, func(b *testing.B) {
			for _, layout := range []string{"Mixed", "Inline", "External"} {
				b.Run(layout, func(b *testing.B) {
					var (
						d = makeReadBenchmarkDataset(size.keys, layout)
						s = populateReadBenchmark(b, d, openLMDBBenchmark).(*lmdbBenchmarkStore)
					)

					if layout == "Mixed" {
						b.Run("GetInline", func(b *testing.B) { benchmarkLMDBRawGet(b, d, s, benchmarkGetInline) })
						b.Run("GetExternal", func(b *testing.B) { benchmarkLMDBRawGet(b, d, s, benchmarkGetExternal) })
						b.Run("GetMiss", func(b *testing.B) { benchmarkLMDBRawGet(b, d, s, benchmarkGetMiss) })
					}

					b.Run("Scan100", func(b *testing.B) { benchmarkLMDBRawScan(b, d, s, 100) })
					b.Run("Scan1000", func(b *testing.B) { benchmarkLMDBRawScan(b, d, s, 1_000) })
				})
			}
		})
	}
}

// BenchmarkLMDBRawPoint measures 65,536 zero-copy LMDB point reads on 1M keys.
func BenchmarkLMDBRawPoint(b *testing.B) {
	b.StopTimer()
	var (
		d = makeBenchmarkDataset(false)
		s = populateReadBenchmark(b, d, openLMDBBenchmark).(*lmdbBenchmarkStore)
	)

	rng := rand.New(rand.NewSource(benchmarkSeed))
	var points = make([]int, benchmarkPointCount)
	for i := range points {
		points[i] = rng.Intn(benchmarkKeyCount)
	}

	txn, err := s.openRawReadTxn()
	if err != nil {
		b.Fatal(err)
	}
	defer txn.Abort()

	var latencies = make([]time.Duration, len(points))
	b.ResetTimer()
	b.StartTimer()
	for range b.N {
		for i, key := range points {
			var query = d.mutations[key].Key
			start := time.Now()
			if err = txn.Renew(); err != nil {
				b.Fatal(err)
			}

			value, getErr := txn.Get(s.dbi, query)
			if getErr != nil || !bytes.Equal(value, d.value(key)) {
				txn.Reset()
				b.Fatalf("raw get key %d: length %d, error %v", key, len(value), getErr)
			}

			txn.Reset()
			latencies[i] = time.Since(start)
		}
	}

	b.StopTimer()
	slices.Sort(latencies)
	b.ReportMetric(float64(latencies[(len(latencies)*50+99)/100-1].Nanoseconds()), "p50-ns")
	b.ReportMetric(float64(latencies[(len(latencies)*99+99)/100-1].Nanoseconds()), "p99-ns")
}

// BenchmarkLMDBConcurrentPointRead measures copied and RawRead LMDB point lookups at 1, 4, and 8 readers.
func BenchmarkLMDBConcurrentPointRead(b *testing.B) {
	var (
		d = makeReadBenchmarkDataset(benchmarkKeyCount, "Mixed")
		s = populateReadBenchmark(b, d, openLMDBBenchmark).(*lmdbBenchmarkStore)
	)

	b.Run("Copied", func(b *testing.B) {
		for _, goroutines := range []int{1, 4, 8} {
			b.Run(fmt.Sprintf("%d", goroutines), func(b *testing.B) {
				benchmarkConcurrentPointRead(b, d, goroutines, func(workerID int) (func(ops int, trace []int) error, func(), error) {
					var offset = workerID * (benchmarkPointCount / goroutines)
					return func(ops int, trace []int) error {
						for i := range ops {
							var mutation = d.mutations[trace[(offset+i)%len(trace)]]
							value, err := s.Get(mutation.Key)
							if err != nil || !bytes.Equal(value, mutation.Value) {
								return fmt.Errorf("copied get key %x: length %d, error %v", mutation.Key, len(value), err)
							}
						}

						return nil
					}, nil, nil
				})
			})
		}
	})

	b.Run("RawRead", func(b *testing.B) {
		for _, goroutines := range []int{1, 4, 8} {
			b.Run(fmt.Sprintf("%d", goroutines), func(b *testing.B) {
				benchmarkConcurrentPointRead(b, d, goroutines, func(workerID int) (func(ops int, trace []int) error, func(), error) {
					runtime.LockOSThread()
					txn, err := s.openRawReadTxn()
					if err != nil {
						runtime.UnlockOSThread()
						return nil, nil, err
					}

					var offset = workerID * (benchmarkPointCount / goroutines)
					var run = func(ops int, trace []int) error {
						for i := range ops {
							var mutation = d.mutations[trace[(offset+i)%len(trace)]]
							if err := txn.Renew(); err != nil {
								return err
							}

							value, getErr := txn.Get(s.dbi, mutation.Key)
							if getErr != nil || !bytes.Equal(value, mutation.Value) {
								txn.Reset()
								return fmt.Errorf("raw get key %x: length %d, error %v", mutation.Key, len(value), getErr)
							}

							txn.Reset()
						}

						return nil
					}
					var cleanup = func() {
						txn.Abort()
						runtime.UnlockOSThread()
					}

					return run, cleanup, nil
				})
			})
		}
	})
}

func benchmarkLMDBRawGet(b *testing.B, d benchmarkDataset, s *lmdbBenchmarkStore, kind int) {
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

	txn, err := s.openRawReadTxn()
	if err != nil {
		b.Fatal(err)
	}
	defer txn.Abort()

	b.StartTimer()
	for i := 0; i < b.N; i++ {
		var q = i % len(queries)
		if err = txn.Renew(); err != nil {
			b.Fatal(err)
		}

		value, getErr := txn.Get(s.dbi, queries[q])
		switch kind {
		case benchmarkGetMiss:
			if !lmdb.IsNotFound(getErr) || value != nil {
				txn.Reset()
				b.Fatalf("raw get missing key %x: %x, %v", queries[q], value, getErr)
			}
		default:
			if getErr != nil || !bytes.Equal(value, values[q]) {
				txn.Reset()
				b.Fatalf("raw get key %x: length %d, error %v", queries[q], len(value), getErr)
			}
		}

		txn.Reset()
	}
}

func benchmarkLMDBRawScan(b *testing.B, d benchmarkDataset, s *lmdbBenchmarkStore, width int) {
	b.StopTimer()
	var starts = benchmarkScanStarts(len(d.mutations), width)
	txn, cur, err := s.openRawReadCursor()
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		cur.Close()
		txn.Abort()
	}()

	b.StartTimer()
	for i := 0; i < b.N; i++ {
		var start = starts[i%len(starts)]
		if err = txn.Renew(); err != nil {
			b.Fatal(err)
		}
		if err = cur.Renew(txn); err != nil {
			txn.Reset()
			b.Fatal(err)
		}

		if err = verifyLMDBRawScan(cur, d, start, start+width); err != nil {
			txn.Reset()
			b.Fatal(err)
		}

		txn.Reset()
	}

	b.StopTimer()
	b.ReportMetric(float64(width)*float64(b.N)/b.Elapsed().Seconds(), "keys/s")
}

func verifyLMDBRawScan(cur *lmdb.Cursor, d benchmarkDataset, start, end int) (err error) {
	var upper [benchmarkKeySize]byte
	binary.BigEndian.PutUint32(upper[:], uint32(end))

	var index = start
	key, value, err := cur.Get(d.mutations[start].Key, nil, lmdb.SetRange)
	for err == nil && bytes.Compare(key, upper[:]) < 0 {
		if index >= end || !bytes.Equal(key, d.mutations[index].Key) || !bytes.Equal(value, d.value(index)) {
			return fmt.Errorf("unexpected entry at key %d", index)
		}

		index++
		key, value, err = cur.Get(nil, nil, lmdb.Next)
	}

	if err != nil && !lmdb.IsNotFound(err) {
		return err
	}
	if index != end {
		return fmt.Errorf("read %d entries, want %d", index-start, end-start)
	}

	return nil
}
