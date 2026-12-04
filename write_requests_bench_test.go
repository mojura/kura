package kura

import (
	"bytes"
	"math/rand"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

// BenchmarkWriteRequests measures durable requests with different batch sizes
// and the resulting commit, page, and record work.
func BenchmarkWriteRequests(b *testing.B) {
	var d = makeReadBenchmarkDataset(benchmarkBatchSize*32, "Mixed")
	b.Run("Ordered", func(b *testing.B) {
		b.Run("Put", func(b *testing.B) { benchmarkWriteRequests(b, d.mutations, nil, 1, false) })
		b.Run("Batch16", func(b *testing.B) { benchmarkWriteRequests(b, d.mutations, nil, 16, false) })
		b.Run("Batch256", func(b *testing.B) { benchmarkWriteRequests(b, d.mutations, nil, 256, false) })
		b.Run("Batch4096", func(b *testing.B) {
			benchmarkWriteRequests(b, d.mutations, nil, benchmarkBatchSize, false)
		})
	})
	b.Run("Shuffled", func(b *testing.B) {
		var mutations = slices.Clone(d.mutations)
		rng := rand.New(rand.NewSource(benchmarkSeed))
		rng.Shuffle(len(mutations), func(i, j int) { mutations[i], mutations[j] = mutations[j], mutations[i] })
		b.Run("Batch256", func(b *testing.B) { benchmarkWriteRequests(b, mutations, nil, 256, false) })
		b.Run("Batch4096", func(b *testing.B) { benchmarkWriteRequests(b, mutations, nil, benchmarkBatchSize, false) })
	})
	b.Run("UpdateDelete", func(b *testing.B) {
		var mutations = slices.Clone(d.mutations)
		var inline = bytes.Repeat([]byte{0x10}, len(d.inline))
		var external = bytes.Repeat([]byte{0x20}, len(d.external))
		for i := range mutations {
			switch i % 4 {
			case 0, 1:
				mutations[i].Remove = true
				mutations[i].Value = nil
			case 2:
				mutations[i].Value = inline
			case 3:
				mutations[i].Value = external
			}
		}

		b.Run("Batch256", func(b *testing.B) { benchmarkWriteRequests(b, mutations, &d, 256, false) })
		b.Run("Batch4096", func(b *testing.B) { benchmarkWriteRequests(b, mutations, &d, benchmarkBatchSize, false) })
	})
	b.Run("Concurrent", func(b *testing.B) {
		b.Run("Put", func(b *testing.B) { benchmarkWriteRequests(b, d.mutations, nil, 1, true) })
		b.Run("Batch16", func(b *testing.B) { benchmarkWriteRequests(b, d.mutations, nil, 16, true) })
	})
}

func benchmarkWriteRequests(b *testing.B, mutations []tree.Mutation, seed *benchmarkDataset, width int, concurrent bool) {
	b.Helper()
	var s = openWriteStageStore(b)
	if seed != nil {
		seed.populate(b, &kuraBenchmarkStore{Store: s})
	}

	var (
		g           = s.live.Load().generation
		initialTx   = g.index.Metadata().TxID
		initialPage = g.index.NextOffset()
		initialLog  = g.values.Size()
	)

	b.ResetTimer()
	switch concurrent {
	case true:
		var request atomic.Uint64
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				var i = int(request.Add(1) - 1)
				if err := benchmarkWriteRequest(s, mutations, i, width); err != nil {
					b.Error(err)
				}
			}
		})
	default:
		for i := range b.N {
			if err := benchmarkWriteRequest(s, mutations, i, width); err != nil {
				b.Fatal(err)
			}
		}
	}

	b.StopTimer()
	var (
		commits   = g.index.Metadata().TxID - initialTx
		pageBytes = g.index.NextOffset() - initialPage
		logBytes  = g.values.Size() - initialLog
		records   = logBytes / (valuelog.HeaderSize + benchmarkKeySize + benchmarkLogSize)
		requests  = float64(b.N)
	)

	b.ReportMetric(requests*float64(width)/b.Elapsed().Seconds(), "writes/s")
	b.ReportMetric(float64(commits)/requests, "commits/request")
	b.ReportMetric(float64(pageBytes/disk.PageSize)/requests, "index-pages/request")
	b.ReportMetric(float64(pageBytes)/requests, "index-page-B/request")
	// Each measured transaction changes the nonempty tree and writes its superblock.
	b.ReportMetric(float64(2*commits)/requests, "index-writes/request")
	b.ReportMetric(float64(2*commits)/requests, "index-syncs/request")
	b.ReportMetric(float64(logBytes)/requests, "log-B/request")
	b.ReportMetric(float64(records)/requests, "log-records/request")
	switch {
	case concurrent && width > 1:
		// Every 16-key request has external records.
		b.ReportMetric(float64(commits)/requests, "log-syncs/request")
	case !concurrent:
		b.ReportMetric(float64(benchmarkRequestsWithLog(mutations, b.N, width))/requests, "log-syncs/request")
	}
}

func benchmarkWriteRequest(s *Store, mutations []tree.Mutation, i, width int) (err error) {
	var start = i % (len(mutations) / width) * width
	if width == 1 {
		var m = mutations[start]
		return s.Put(m.Key, m.Value)
	}

	return s.write(mutations[start : start+width])
}

func benchmarkRequestsWithLog(mutations []tree.Mutation, requests, width int) (count int) {
	for i := range requests {
		var start = i % (len(mutations) / width) * width
		for _, m := range mutations[start : start+width] {
			if !m.Remove && len(m.Value) > valuelog.InlineLimit {
				count++
				break
			}
		}
	}

	return count
}

// BenchmarkWriterCollection measures the existing batching timer with an idle
// queue or enough ready requests to fill a group.
func BenchmarkWriterCollection(b *testing.B) {
	var w writer
	b.Run("Timeout", func(b *testing.B) {
		var requests = make(chan writeRequest, groupLimit)
		var batch [groupLimit]writeRequest
		b.ResetTimer()
		for range b.N {
			if n, _ := w.collect(requests, &batch); n != 1 {
				b.Fatalf("collected %d requests, want 1", n)
			}
		}
	})
	b.Run("Ready", func(b *testing.B) {
		var requests = make(chan writeRequest, groupLimit)
		var batch [groupLimit]writeRequest
		var collected int
		b.ResetTimer()
		b.StopTimer()
		for range b.N {
			for range groupLimit - 1 {
				requests <- writeRequest{}
			}

			b.StartTimer()
			var n, _ = w.collect(requests, &batch)
			b.StopTimer()
			collected += n
			for len(requests) > 0 {
				<-requests
			}
		}

		b.ReportMetric(float64(collected)/float64(b.N), "requests/group")
	})
}

// BenchmarkWriterDelivery isolates assembly and acknowledgement on the
// writer's closed-store path, which has no tree or file work.
func BenchmarkWriterDelivery(b *testing.B) {
	var d = makeReadBenchmarkDataset(benchmarkBatchSize, "Mixed")
	var tests = []struct {
		name     string
		keys     int
		requests int
	}{
		{name: "One128", keys: 128, requests: 1},
		{name: "Eight128", keys: 128, requests: 8},
		{name: "One4096", keys: benchmarkBatchSize, requests: 1},
		{name: "Eight4096", keys: benchmarkBatchSize, requests: 8},
	}

	for _, tt := range tests {
		b.Run(tt.name, func(b *testing.B) {
			var w writer
			var s Store
			var batch = make([]writeRequest, tt.requests)
			var width = tt.keys / tt.requests
			for i := range batch {
				batch[i] = writeRequest{
					mutations: d.mutations[i*width : (i+1)*width],
					result:    make(chan error, 1),
				}
			}

			b.ResetTimer()
			for range b.N {
				w.commit(&s, batch)
				for _, req := range batch {
					if err := <-req.result; err != ErrClosed {
						b.Fatalf("acknowledged %v, want %v", err, ErrClosed)
					}
				}
			}
		})
	}
}
