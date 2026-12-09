package kura

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mojura/kura/internal/tree"
)

const (
	mixedKeyCount        = 100_000
	mixedPointReaders    = 4
	mixedScanReaders     = 2
	mixedWriters         = 2
	mixedScanWidth       = 100
	mixedCompactionCount = 3
	mixedCompactDelay    = 100 * time.Millisecond
	mixedMaxSamples      = 262_144
)

// BenchmarkMixedConcurrent measures point-read, Scan100, and durable-write
// throughput and tail latency while periodic live compactions run concurrently.
func BenchmarkMixedConcurrent(b *testing.B) {
	var modes = []struct {
		name string
		mode SyncMode
	}{
		{name: "SyncNormal", mode: SyncNormal},
		{name: "SyncFull", mode: SyncFull},
	}

	for _, tc := range modes {
		b.Run(tc.name, func(sub *testing.B) {
			benchmarkMixedConcurrent(sub, tc.mode)
		})
	}
}

func benchmarkMixedConcurrent(b *testing.B, mode SyncMode) {
	b.StopTimer()
	var (
		inline   = bytes.Repeat([]byte{0x1a}, benchmarkInlineSize)
		external = bytes.Repeat([]byte{0x2b}, benchmarkLogSize)
		keys     = make([][benchmarkKeySize]byte, mixedKeyCount)
		muts     = make([]tree.Mutation, mixedKeyCount)
	)

	for i := range keys {
		binary.BigEndian.PutUint32(keys[i][:], uint32(i))
		var val = external
		if i%2 == 0 {
			val = inline
		}
		muts[i] = tree.Mutation{Key: keys[i][:], Value: val}
	}

	s, err := NewStoreWithOptions(b.TempDir(), Options{SyncMode: mode})
	if err != nil {
		b.Fatalf("open store: %v", err)
	}
	defer func() {
		if closeErr := s.Close(); closeErr != nil {
			b.Errorf("close store: %v", closeErr)
		}
	}()

	for start := 0; start < len(muts); start += benchmarkBatchSize {
		var end = min(start+benchmarkBatchSize, len(muts))
		if err = s.write(muts[start:end]); err != nil {
			b.Fatalf("seed [%d, %d): %v", start, end, err)
		}
	}

	var (
		readStats    latencyCollector
		scanStats    latencyCollector
		writeStats   latencyCollector
		compactStats latencyCollector
		totalElapsed time.Duration
	)

	for range b.N {
		var (
			stop         = make(chan struct{})
			ready        sync.WaitGroup
			wg           sync.WaitGroup
			startCh      = make(chan struct{})
			errCh        = make(chan error, mixedPointReaders+mixedScanReaders+mixedWriters+1)
			pointLocal   = make([]latencyCollector, mixedPointReaders)
			scanLocal    = make([]latencyCollector, mixedScanReaders)
			writeLocal   = make([]latencyCollector, mixedWriters)
			compactLocal latencyCollector
			stopFlag     atomic.Bool
		)

		ready.Add(mixedPointReaders + mixedScanReaders + mixedWriters + 1)

		for r := range mixedPointReaders {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				var (
					rng = rand.New(rand.NewSource(int64(benchmarkSeed + id + 1)))
					col = &pointLocal[id]
				)

				col.reserve(32_768)
				ready.Done()
				<-startCh

				for i := 0; !stopFlag.Load(); i++ {
					var (
						idx = rng.Intn(mixedKeyCount)
						key = keys[idx][:]
						t0  = time.Now()
					)

					var opErr error
					switch i % 2 {
					case 0:
						var stackBuf [bucketKeyStackSize]byte
						opErr = s.viewRaw(joinPrefix(&stackBuf, rootBucketPrefix, key), func(val []byte) error {
							if len(val) == 0 {
								return fmt.Errorf("empty value for key %d", idx)
							}
							return nil
						})
					default:
						var val []byte
						val, opErr = s.Get(key)
						if opErr == nil && len(val) == 0 {
							opErr = fmt.Errorf("empty value for key %d", idx)
						}
					}

					col.record(time.Since(t0))
					if opErr != nil {
						errCh <- fmt.Errorf("point reader %d key %d: %w", id, idx, opErr)
						return
					}
				}
			}(r)
		}

		for r := range mixedScanReaders {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				var (
					rng   = rand.New(rand.NewSource(int64(benchmarkSeed + 100 + id)))
					col   = &scanLocal[id]
					upper [benchmarkKeySize]byte
				)

				col.reserve(8_192)
				ready.Done()
				<-startCh

				for !stopFlag.Load() {
					var (
						startIdx = rng.Intn(mixedKeyCount - mixedScanWidth)
						endIdx   = startIdx + mixedScanWidth
					)

					binary.BigEndian.PutUint32(upper[:], uint32(endIdx))
					var t0 = time.Now()
					it, scanErr := s.Scan(keys[startIdx][:], upper[:])
					if scanErr != nil {
						errCh <- fmt.Errorf("scan reader %d: %w", id, scanErr)
						return
					}

					var count int
					for k, _ := it.Next(); k != nil; k, _ = it.Next() {
						count++
					}

					if itErr := it.Err(); itErr != nil {
						errCh <- fmt.Errorf("scan reader %d iter: %w", id, itErr)
						return
					}
					if count != mixedScanWidth {
						errCh <- fmt.Errorf("scan reader %d count %d, want %d", id, count, mixedScanWidth)
						return
					}

					col.record(time.Since(t0))
				}
			}(r)
		}

		for w := range mixedWriters {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				var (
					rng      = rand.New(rand.NewSource(int64(benchmarkSeed + 200 + id)))
					col      = &writeLocal[id]
					valInl   = bytes.Clone(inline)
					valExt   = bytes.Clone(external)
					revision byte
				)

				col.reserve(8_192)
				ready.Done()
				<-startCh

				for !stopFlag.Load() {
					revision++
					var (
						idx = rng.Intn(mixedKeyCount)
						val = valExt
					)

					if idx%2 == 0 {
						val = valInl
					}
					val[0] = revision

					var t0 = time.Now()
					if putErr := s.Put(keys[idx][:], val); putErr != nil {
						errCh <- fmt.Errorf("writer %d key %d: %w", id, idx, putErr)
						return
					}

					col.record(time.Since(t0))
				}
			}(w)
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				stopFlag.Store(true)
				close(stop)
			}()

			ready.Done()
			<-startCh

			for c := range mixedCompactionCount {
				time.Sleep(mixedCompactDelay)
				var t0 = time.Now()
				if compactErr := s.Compact(); compactErr != nil {
					errCh <- fmt.Errorf("compaction %d: %w", c, compactErr)
					return
				}

				compactLocal.record(time.Since(t0))
			}

			time.Sleep(mixedCompactDelay)
		}()

		ready.Wait()
		var iterStart = time.Now()
		b.StartTimer()
		close(startCh)
		wg.Wait()
		b.StopTimer()
		totalElapsed += time.Since(iterStart)

		close(errCh)
		for workerErr := range errCh {
			if workerErr != nil {
				b.Fatal(workerErr)
			}
		}

		for i := range pointLocal {
			readStats.merge(&pointLocal[i])
		}

		for i := range scanLocal {
			scanStats.merge(&scanLocal[i])
		}

		for i := range writeLocal {
			writeStats.merge(&writeLocal[i])
		}

		compactStats.merge(&compactLocal)
	}

	var secs = totalElapsed.Seconds()
	if secs <= 0 {
		secs = 1e-9
	}

	b.ReportMetric(float64(readStats.count)/secs, "reads/s")
	b.ReportMetric(float64(scanStats.count)/secs, "scans/s")
	b.ReportMetric(float64(writeStats.count)/secs, "writes/s")
	b.ReportMetric(readStats.percentileUS(50), "read-p50-us")
	b.ReportMetric(readStats.percentileUS(99), "read-p99-us")
	b.ReportMetric(float64(readStats.maxNS)/1e3, "read-max-us")
	b.ReportMetric(scanStats.percentileUS(50), "scan-p50-us")
	b.ReportMetric(scanStats.percentileUS(99), "scan-p99-us")
	b.ReportMetric(float64(scanStats.maxNS)/1e3, "scan-max-us")
	b.ReportMetric(writeStats.percentileUS(50), "write-p50-us")
	b.ReportMetric(writeStats.percentileUS(99), "write-p99-us")
	b.ReportMetric(float64(writeStats.maxNS)/1e3, "write-max-us")
	b.ReportMetric(float64(compactStats.maxNS)/1e6, "compact-max-ms")
}

type latencyCollector struct {
	samples []int64
	count   int64
	maxNS   int64
	sorted  bool
}

func (c *latencyCollector) reserve(n int) {
	c.samples = make([]int64, 0, n)
}

func (c *latencyCollector) record(d time.Duration) {
	var ns = d.Nanoseconds()
	c.count++
	if ns > c.maxNS {
		c.maxNS = ns
	}
	if len(c.samples) < mixedMaxSamples {
		c.samples = append(c.samples, ns)
		c.sorted = false
	}
}

func (c *latencyCollector) merge(other *latencyCollector) {
	c.count += other.count
	if other.maxNS > c.maxNS {
		c.maxNS = other.maxNS
	}
	c.samples = append(c.samples, other.samples...)
	c.sorted = false
}

func (c *latencyCollector) percentileUS(p int) (us float64) {
	if len(c.samples) == 0 {
		return 0
	}
	if !c.sorted {
		slices.Sort(c.samples)
		c.sorted = true
	}

	var idx = (len(c.samples)*p + 99) / 100
	if idx <= 0 {
		idx = 1
	}
	if idx > len(c.samples) {
		idx = len(c.samples)
	}

	return float64(c.samples[idx-1]) / 1e3
}
