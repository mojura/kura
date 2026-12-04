package kura

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"runtime"
	"sync/atomic"
	"testing"
)

// BenchmarkPointLookup measures tree traversal, parallel reads, and snapshot pinning.
func BenchmarkPointLookup(b *testing.B) {
	for _, size := range []struct {
		name string
		keys int
	}{{"Fit", benchmarkBatchSize}, {"Oversize", benchmarkKeyCount}} {
		b.Run(size.name, func(b *testing.B) {
			var d = makeReadBenchmarkDataset(size.keys, "Mixed")
			var s = populateReadBenchmark(b, d, openKuraBenchmark).(*kuraBenchmarkStore)
			rng := rand.New(rand.NewSource(benchmarkSeed))
			var trace [benchmarkPointCount]int
			for i := range trace {
				trace[i] = rng.Intn(len(d.mutations))
			}

			b.Run("Tree", func(b *testing.B) { benchmarkPointTree(b, s.live.Load(), d, trace[:]) })
			b.Run("Parallel", func(b *testing.B) { benchmarkParallelGet(b, s.Store, d, trace[:], false) })
			b.Run("WithWriter", func(b *testing.B) { benchmarkParallelGet(b, s.Store, d, trace[:], true) })
			b.Run("Pin", func(b *testing.B) { benchmarkParallelPin(b, s.Store) })
		})
	}
}

func benchmarkPointTree(b *testing.B, view *snapshot, d benchmarkDataset, trace []int) {
	var stackBuf [bucketKeyStackSize]byte
	for i := range b.N {
		var key = joinPrefix(&stackBuf, rootBucketPrefix, d.mutations[trace[i%len(trace)]].Key)
		entry, found, err := view.generation.read.Get(view.root, key)
		if err != nil || !found || !bytes.Equal(entry.Key, key) {
			b.Fatalf("lookup %x returned %x, %t, %v", key, entry.Key, found, err)
		}
	}
}

func benchmarkParallelGet(b *testing.B, s *Store, d benchmarkDataset, trace []int, writes bool) {
	b.StopTimer()
	var missing [benchmarkKeySize]byte
	binary.BigEndian.PutUint32(missing[:], uint32(len(d.mutations)))

	var (
		started  = make(chan struct{})
		stop     = make(chan struct{})
		done     = make(chan struct{})
		batches  int
		writeErr error
		workers  atomic.Uint64
		stride   = len(trace) / runtime.GOMAXPROCS(0)
	)

	if writes {
		go func() {
			defer close(done)
			<-started
			for {
				select {
				case <-stop:
					return
				default:
					if writeErr = s.write(d.mutations[:256]); writeErr != nil {
						return
					}
					batches++
				}
			}
		}()
	}

	b.StartTimer()
	close(started)
	b.RunParallel(func(pb *testing.PB) {
		var start = int(workers.Add(1)-1) * stride
		for i := start; pb.Next(); i++ {
			if i%8 == 0 {
				if value, err := s.Get(missing[:]); err != ErrNotFound || value != nil {
					b.Errorf("missing key returned %x, %v", value, err)
					return
				}
				continue
			}

			var mutation = d.mutations[trace[i%len(trace)]]
			if value, err := s.Get(mutation.Key); err != nil || !bytes.Equal(value, mutation.Value) {
				b.Errorf("Get(%x) returned %d bytes, %v", mutation.Key, len(value), err)
				return
			}
		}
	})
	b.StopTimer()
	close(stop)
	if writes {
		<-done
		if writeErr != nil {
			b.Fatal(writeErr)
		}
		b.ReportMetric(float64(batches), "overlapping-batches")
	}
}

func benchmarkParallelPin(b *testing.B, s *Store) {
	var workers atomic.Uint32
	b.RunParallel(func(pb *testing.PB) {
		var shard = workers.Add(1) - 1
		for pb.Next() {
			view, err := s.pin(shard)
			if err != nil {
				b.Error(err)
				return
			}
			if err = view.generation.release(shard); err != nil {
				b.Error(err)
				return
			}
			shard++
		}
	})
}
