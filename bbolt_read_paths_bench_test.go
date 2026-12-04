//go:build bbolt

package kura

import (
	"bytes"
	"fmt"
	"testing"
)

// BenchmarkBoltReadPaths gives the same verified read workloads a bbolt reference.
func BenchmarkBoltReadPaths(b *testing.B) {
	benchmarkReadPaths(b, openBoltBenchmark)
}

// BenchmarkBoltConcurrentPointRead measures bbolt point lookups at 1, 4, and 8 readers.
func BenchmarkBoltConcurrentPointRead(b *testing.B) {
	var (
		d = makeReadBenchmarkDataset(benchmarkKeyCount, "Mixed")
		s = populateReadBenchmark(b, d, openBoltBenchmark).(*boltBenchmarkStore)
	)

	for _, goroutines := range []int{1, 4, 8} {
		b.Run(fmt.Sprintf("%d", goroutines), func(b *testing.B) {
			benchmarkConcurrentPointRead(b, d, goroutines, func(workerID int) (func(ops int, trace []int) error, func(), error) {
				var offset = workerID * (benchmarkPointCount / goroutines)
				return func(ops int, trace []int) error {
					for i := range ops {
						var mutation = d.mutations[trace[(offset+i)%len(trace)]]
						value, err := s.Get(mutation.Key)
						if err != nil || !bytes.Equal(value, mutation.Value) {
							return fmt.Errorf("bbolt get key %x: length %d, error %v", mutation.Key, len(value), err)
						}
					}

					return nil
				}, nil, nil
			})
		})
	}
}

// BenchmarkBoltDurableWrites measures durable single-key and 1,000-key commits on bbolt.
func BenchmarkBoltDurableWrites(b *testing.B) {
	benchmarkDurableWrites(b, openBoltBenchmark)
}
