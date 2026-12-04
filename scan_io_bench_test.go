package kura

import (
	"bytes"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

// BenchmarkScanIO compares verified mixed scans and models value-log reads from
// the snapshot's actual offsets in each layout.
func BenchmarkScanIO(b *testing.B) {
	for _, size := range []struct {
		name string
		keys int
	}{{"Small", 4 * benchmarkBatchSize}, {"Million", benchmarkKeyCount}} {
		b.Run(size.name, func(b *testing.B) {
			for _, layout := range []string{"Sequential", "Shuffled", "Overwritten", "Compacted"} {
				b.Run(layout, func(b *testing.B) { benchmarkScanIO(b, size.keys, layout) })
			}
		})
	}
}

func benchmarkScanIO(b *testing.B, keys int, layout string) {
	var d = makeReadBenchmarkDataset(keys, "Mixed")
	var shuffled = d
	shuffled.mutations = slices.Clone(d.mutations)
	rng := rand.New(rand.NewSource(benchmarkSeed))
	rng.Shuffle(keys, func(i, j int) {
		shuffled.mutations[i], shuffled.mutations[j] = shuffled.mutations[j], shuffled.mutations[i]
	})

	var inserts = d
	if layout == "Shuffled" {
		inserts = shuffled
	}
	var s = populateReadBenchmark(b, inserts, openKuraBenchmark).(*kuraBenchmarkStore)
	if layout == "Overwritten" || layout == "Compacted" {
		shuffled.mutations = shuffled.mutations[:keys/4]
		shuffled.populate(b, s)
	}

	var compactTime time.Duration
	if layout == "Compacted" {
		start := time.Now()
		if err := s.Compact(); err != nil {
			b.Fatal(err)
		}
		compactTime = time.Since(start)
	}

	for _, width := range []struct {
		scan   string
		layout string
		keys   int
	}{{"Scan100", "Layout100", 100}, {"Scan1000", "Layout1000", 1_000}} {
		b.Run(width.scan, func(b *testing.B) { benchmarkScanPath(b, d, s, width.keys) })
		b.Run(width.layout, func(b *testing.B) {
			b.StopTimer()
			var stats = measureScanIO(b, d, s.live.Load(), width.keys)
			indexBytes, valueBytes, err := s.sizes()
			if err != nil {
				b.Fatal(err)
			}
			b.ReportMetric(float64(indexBytes), "index-B")
			b.ReportMetric(float64(valueBytes), "log-B")
			if compactTime != 0 {
				b.ReportMetric(float64(compactTime.Milliseconds()), "compact-ms")
			}
			stats.report(b)
		})
	}
}

type scanIOStats struct {
	records       int
	consecutive   int
	maxRun        int
	pairReads     int
	leafPairReads int
	groupReads    int
	earlyBytes    uint64
	bytes         uint64
}

func (s scanIOStats) report(b *testing.B) {
	b.ReportMetric(float64(s.records)/benchmarkScanCount, "records/scan")
	b.ReportMetric(float64(s.consecutive)*100/(float64(s.records)-benchmarkScanCount), "adjacent-%")
	b.ReportMetric(float64(s.maxRun), "max-run-records")
	b.ReportMetric(float64(s.pairReads)/benchmarkScanCount, "pair-reads/scan")
	b.ReportMetric(float64(s.leafPairReads)/benchmarkScanCount, "leaf-pair-reads/scan")
	b.ReportMetric(float64(s.groupReads)/benchmarkScanCount, "4KiB-reads/scan")
	b.ReportMetric(float64(s.bytes)/benchmarkScanCount, "log-B/scan")
	b.ReportMetric(float64(s.earlyBytes)/benchmarkScanCount, "first-pair-B/scan")
}

func measureScanIO(b *testing.B, d benchmarkDataset, view *snapshot, width int) (stats scanIOStats) {
	b.Helper()
	for _, start := range benchmarkScanStarts(len(d.mutations), width) {
		var leaf uint64
		cursor, err := tree.MakeCursor(func(offset uint64) (*disk.Page, error) {
			leaf = offset
			return view.generation.read(offset)
		}, view.root, frameBucketKey(rootBucketPrefix, d.mutations[start].Key))
		if err != nil {
			b.Fatal(err)
		}

		var (
			previousEnd, previousLeaf, groupBytes uint64
			records, run                          int
			pairPending, leafPairPending          bool
		)

		for i := range width {
			entry, found, nextErr := cursor.Next()
			if nextErr != nil || !found || !bytes.Equal(entry.Key, d.mutations[start+i].Key) {
				b.Fatalf("resolve scan key %d: found %v, error %v", start+i, found, nextErr)
			}
			if entry.Ref.Length == 0 {
				continue
			}

			var size = uint64(valuelog.HeaderSize+len(entry.Key)) + uint64(entry.Ref.Length)
			var adjacent = records > 0 && previousEnd == entry.Ref.Offset
			switch adjacent {
			case true:
				run++
				stats.consecutive++
			default:
				run = 1
			}
			stats.maxRun = max(stats.maxRun, run)

			if !adjacent || groupBytes+size > disk.PageSize {
				stats.groupReads++
				groupBytes = 0
			}
			groupBytes += size
			pairPending = !(pairPending && adjacent)
			leafPairPending = !(leafPairPending && adjacent && leaf == previousLeaf)
			if pairPending {
				stats.pairReads++
			}
			if leafPairPending {
				stats.leafPairReads++
			}
			if records == 0 || records == 1 && adjacent && leaf == previousLeaf {
				stats.earlyBytes += size
			}

			previousEnd, previousLeaf = entry.Ref.Offset+size, leaf
			records++
			stats.records++
			stats.bytes += size
		}
	}

	return stats
}
