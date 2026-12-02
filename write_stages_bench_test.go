package kura

import (
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

// BenchmarkWriteStages profiles sequential durable batches with and without the writer queue.
func BenchmarkWriteStages(b *testing.B) {
	var d = makeReadBenchmarkDataset(benchmarkBatchSize*32, "Mixed")
	b.Run("Queued", func(b *testing.B) {
		var s = openWriteStageStore(b)
		benchmarkWriteBatches(b, d, s.write)
	})
	b.Run("Commit", func(b *testing.B) {
		var s = openWriteStageStore(b)
		benchmarkWriteBatches(b, d, func(mutations []tree.Mutation) error {
			return s.commit([]writeRequest{{mutations: mutations}})
		})
	})
	b.Run("Stages", func(b *testing.B) {
		var s = openWriteStageStore(b)
		benchmarkCommitStages(b, d, s.live.Load().generation)
	})
	b.Run("ShuffledStages", func(b *testing.B) {
		var shuffled = d
		shuffled.mutations = slices.Clone(d.mutations)
		rng := rand.New(rand.NewSource(benchmarkSeed))
		rng.Shuffle(len(shuffled.mutations), func(i, j int) {
			shuffled.mutations[i], shuffled.mutations[j] = shuffled.mutations[j], shuffled.mutations[i]
		})
		var s = openWriteStageStore(b)
		benchmarkCommitStages(b, shuffled, s.live.Load().generation)
	})
}

func openWriteStageStore(b *testing.B) (s *Store) {
	b.Helper()
	s, err := NewStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			b.Error(closeErr)
		}
	})
	return s
}

func benchmarkWriteBatches(b *testing.B, d benchmarkDataset, commit func([]tree.Mutation) error) {
	b.Helper()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var start = i * benchmarkBatchSize % len(d.mutations)
		if err := commit(d.mutations[start : start+benchmarkBatchSize]); err != nil {
			b.Fatal(err)
		}
	}

	b.StopTimer()
}

func benchmarkCommitStages(b *testing.B, d benchmarkDataset, g *generation) {
	var (
		editTime, encodeTime, appendTime, flushTime, logSyncTime, indexCommitTime time.Duration
		indexBytes, appendCalls                                                   uint64
		indexCommits, logSyncs, logWrites, pageLoads                              int
	)

	benchmarkWriteBatches(b, d, func(mutations []tree.Mutation) (err error) {
		start := time.Now()
		var edit = tree.MakeEditor(func(offset uint64) (*disk.Page, error) {
			pageLoads++
			return g.read(offset)
		}, g.index.Metadata().Root)
		for _, m := range mutations {
			if err = edit.Apply(m); err != nil {
				return err
			}
		}

		editTime += time.Since(start)
		var batch = valuelog.MakeBatch(g.values)
		start = time.Now()
		root, pages, logged, err := edit.Encode(g.index.NextOffset(), func(k, v []byte) (ref valuelog.Ref, appendErr error) {
			var before = g.values.Size()
			begin := time.Now()
			ref, appendErr = batch.Append(k, v)
			appendTime += time.Since(begin)
			appendCalls++
			// This fixture's 512-byte values can flush at most once per append.
			if g.values.Size() > before {
				logWrites++
			}
			return ref, appendErr
		})
		encodeTime += time.Since(start)
		if err != nil {
			return err
		}
		if !logged {
			b.Fatal("mixed write batch did not append external values")
		}

		var before = g.values.Size()
		start = time.Now()
		if err = batch.Flush(); err != nil {
			return err
		}
		flushTime += time.Since(start)
		if g.values.Size() > before {
			logWrites++
		}

		start = time.Now()
		if err = g.values.Sync(); err != nil {
			return err
		}

		logSyncs++
		logSyncTime += time.Since(start)
		start = time.Now()
		if err = g.index.Commit(root, pages); err != nil {
			return err
		}

		indexCommitTime += time.Since(start)
		indexBytes += uint64(len(pages))
		indexCommits++
		return nil
	})

	var batches = float64(b.N)
	b.ReportMetric(float64(editTime.Nanoseconds())/batches, "edit-ns/batch")
	b.ReportMetric(float64((encodeTime-appendTime).Nanoseconds())/batches, "encode-ns/batch")
	b.ReportMetric(float64((appendTime+flushTime).Nanoseconds())/batches, "log-append-ns/batch")
	b.ReportMetric(float64(logSyncTime.Nanoseconds())/batches, "log-sync-ns/batch")
	b.ReportMetric(float64(indexCommitTime.Nanoseconds())/batches, "index-commit-ns/batch")
	b.ReportMetric(float64(indexBytes)/batches, "index-page-B/batch")
	b.ReportMetric(float64(indexBytes/disk.PageSize)/batches, "index-pages/batch")
	b.ReportMetric(float64(pageLoads)/batches, "editor-page-loads/batch")
	b.ReportMetric(float64(indexCommits*2)/batches, "index-writes/batch")
	b.ReportMetric(float64(indexCommits*2)/batches, "index-syncs/batch")
	b.ReportMetric(float64(g.values.Size())/batches, "log-B/batch")
	b.ReportMetric(float64(appendCalls)/batches, "log-appends/batch")
	b.ReportMetric(float64(logWrites)/batches, "log-writes/batch")
	b.ReportMetric(float64(logSyncs)/batches, "log-syncs/batch")
}
