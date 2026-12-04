package kura

import (
	"bytes"
	"fmt"
	"math/rand"
	"sync"
	"testing"
)

type concurrentWorkerFactory func(workerID int) (run func(ops int, trace []int) error, cleanup func(), err error)

// BenchmarkKuraConcurrentPointRead measures Kura Store.Get throughput at 1, 4, and 8 readers.
func BenchmarkKuraConcurrentPointRead(b *testing.B) {
	var (
		d = makeReadBenchmarkDataset(benchmarkKeyCount, "Mixed")
		s = populateReadBenchmark(b, d, openKuraBenchmark).(*kuraBenchmarkStore)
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
							return fmt.Errorf("get key %x: length %d, error %v", mutation.Key, len(value), err)
						}
					}

					return nil
				}, nil, nil
			})
		})
	}
}

// BenchmarkKuraConcurrentViewPointRead measures Kura Store.View throughput at 1, 4, and 8 readers.
func BenchmarkKuraConcurrentViewPointRead(b *testing.B) {
	var (
		d = makeReadBenchmarkDataset(benchmarkKeyCount, "Mixed")
		s = populateReadBenchmark(b, d, openKuraBenchmark).(*kuraBenchmarkStore)
	)

	for _, goroutines := range []int{1, 4, 8} {
		b.Run(fmt.Sprintf("%d", goroutines), func(b *testing.B) {
			benchmarkConcurrentPointRead(b, d, goroutines, func(workerID int) (func(ops int, trace []int) error, func(), error) {
				var offset = workerID * (benchmarkPointCount / goroutines)
				return func(ops int, trace []int) error {
					for i := range ops {
						var mutation = d.mutations[trace[(offset+i)%len(trace)]]
						var stackBuf [bucketKeyStackSize]byte
						err := s.viewRaw(joinPrefix(&stackBuf, rootBucketPrefix, mutation.Key), func(value []byte) error {
							if !bytes.Equal(value, mutation.Value) {
								return fmt.Errorf("view key %x: length %d", mutation.Key, len(value))
							}

							return nil
						})
						if err != nil {
							return err
						}
					}

					return nil
				}, nil, nil
			})
		})
	}
}

func makeBenchmarkPointTrace(size, count int) (trace []int) {
	rng := rand.New(rand.NewSource(benchmarkSeed))
	trace = make([]int, count)
	for i := range trace {
		trace[i] = rng.Intn(size)
	}

	return trace
}

func benchmarkConcurrentPointRead(b *testing.B, d benchmarkDataset, goroutines int, makeWorker concurrentWorkerFactory) {
	b.StopTimer()
	var (
		trace = makeBenchmarkPointTrace(len(d.mutations), benchmarkPointCount)
		start = make(chan struct{})
		errs  = make([]error, goroutines)
		ready sync.WaitGroup
		done  sync.WaitGroup
	)

	ready.Add(goroutines)
	done.Add(goroutines)

	for w := range goroutines {
		var ops = b.N / goroutines
		if w < b.N%goroutines {
			ops++
		}

		go func(id, count int) {
			defer done.Done()
			run, cleanup, err := makeWorker(id)
			if cleanup != nil {
				defer cleanup()
			}
			ready.Done()
			<-start
			if err != nil {
				errs[id] = err
				return
			}
			errs[id] = run(count, trace)
		}(w, ops)
	}

	ready.Wait()
	b.StartTimer()
	close(start)
	done.Wait()
	b.StopTimer()

	for _, err := range errs {
		if err != nil {
			b.Fatal(err)
		}
	}

	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "reads/s")
}
