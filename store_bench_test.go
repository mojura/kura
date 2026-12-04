package kura

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mojura/kura/internal/tree"
)

const (
	benchmarkKeyCount   = 1_000_000
	benchmarkKeySize    = 4
	benchmarkInlineSize = 32
	benchmarkLogSize    = 512
	benchmarkBatchSize  = 4_096
	benchmarkPointCount = 65_536
	benchmarkScanCount  = 256
	benchmarkSeed       = 1
)

// BenchmarkStoreMillion measures writes, point reads, and ordered scans at a
// database size of one million live keys.
func BenchmarkStoreMillion(b *testing.B) {
	benchmarkMillion(b, openKuraBenchmark)
}

// BenchmarkStoreMillionSyncMode compares SyncFull, SyncNormal, and SyncNone on
// one million sequential and random writes.
func BenchmarkStoreMillionSyncMode(b *testing.B) {
	var modes = []struct {
		name string
		mode SyncMode
	}{
		{name: "SyncFull", mode: SyncFull},
		{name: "SyncNormal", mode: SyncNormal},
		{name: "SyncNone", mode: SyncNone},
	}

	for _, tc := range modes {
		b.Run(tc.name, func(sub *testing.B) {
			var open = openKuraBenchmarkWithOptions(Options{SyncMode: tc.mode})
			sub.Run("SequentialWrite", func(ss *testing.B) {
				ss.StopTimer()
				var d = makeBenchmarkDataset(false)
				d.measureWrites(ss, open)
			})
			sub.Run("RandomWrite", func(ss *testing.B) {
				ss.StopTimer()
				var d = makeBenchmarkDataset(true)
				d.measureWrites(ss, open)
			})
		})
	}
}

func benchmarkMillion(b *testing.B, open benchmarkOpener) {
	b.Run("SequentialWrite", func(sub *testing.B) {
		sub.StopTimer()
		var d = makeBenchmarkDataset(false)
		d.measureWrites(sub, open)
	})
	b.Run("RandomWrite", func(sub *testing.B) {
		sub.StopTimer()
		var d = makeBenchmarkDataset(true)
		d.measureWrites(sub, open)
	})
	b.Run("Read", func(sub *testing.B) {
		sub.StopTimer()
		var d = makeBenchmarkDataset(false)
		d.measureReads(sub, open)
	})
}

func makeBenchmarkDataset(shuffle bool) (d benchmarkDataset) {
	d.inline = bytes.Repeat([]byte{0x1f}, benchmarkInlineSize)
	d.external = bytes.Repeat([]byte{0x2f}, benchmarkLogSize)
	d.mutations = make([]tree.Mutation, benchmarkKeyCount)
	var keys = make([][benchmarkKeySize]byte, benchmarkKeyCount)
	for i := range keys {
		binary.BigEndian.PutUint32(keys[i][:], uint32(i))
		d.mutations[i] = tree.Mutation{Key: keys[i][:], Value: d.value(i)}
	}

	if shuffle {
		rng := rand.New(rand.NewSource(benchmarkSeed))
		rng.Shuffle(len(d.mutations), func(i, j int) {
			d.mutations[i], d.mutations[j] = d.mutations[j], d.mutations[i]
		})
	}

	return d
}

type benchmarkDataset struct {
	inline    []byte
	external  []byte
	mutations []tree.Mutation
}

func (d benchmarkDataset) value(key int) (value []byte) {
	if key%2 == 0 {
		return d.inline
	}

	return d.external
}

func (d benchmarkDataset) populate(b *testing.B, s benchmarkStore) {
	b.Helper()
	for start := 0; start < len(d.mutations); start += benchmarkBatchSize {
		var end = min(start+benchmarkBatchSize, len(d.mutations))
		if err := s.write(d.mutations[start:end]); err != nil {
			b.Fatalf("write keys at workload positions [%d, %d): %v", start, end, err)
		}
	}
}

func (d benchmarkDataset) measureWrites(b *testing.B, open benchmarkOpener) {
	var dir = filepath.Join(b.TempDir(), "store")
	var indexBytes, logBytes int64
	for range b.N {
		indexBytes, logBytes = d.measureWrite(b, dir, open)
	}

	const rawBytes = benchmarkKeyCount*benchmarkKeySize + benchmarkKeyCount/2*(benchmarkInlineSize+benchmarkLogSize)
	b.ReportMetric(float64(b.N)*benchmarkKeyCount/b.Elapsed().Seconds(), "writes/s")
	b.ReportMetric(float64(indexBytes), "index-B")
	b.ReportMetric(float64(logBytes), "log-B")
	b.ReportMetric(float64(indexBytes+logBytes), "total-B")
	b.ReportMetric(rawBytes, "raw-B")
	b.ReportMetric(100*float64(indexBytes)/rawBytes, "index/raw-%")
}

func (d benchmarkDataset) measureWrite(b *testing.B, dir string, open benchmarkOpener) (indexBytes, logBytes int64) {
	s, err := open(dir)
	if err != nil {
		b.Fatalf("open store: %v", err)
	}
	defer func() {
		if closeErr := s.Close(); closeErr != nil {
			b.Errorf("close store: %v", closeErr)
		}

		if removeErr := os.RemoveAll(dir); removeErr != nil {
			b.Errorf("remove store at %q: %v", dir, removeErr)
		}
	}()

	b.StartTimer()
	d.populate(b, s)
	b.StopTimer()

	if indexBytes, logBytes, err = s.sizes(); err != nil {
		b.Fatal(err)
	}

	return indexBytes, logBytes
}

func (d benchmarkDataset) measureReads(b *testing.B, open benchmarkOpener) {
	s, err := open(b.TempDir())
	if err != nil {
		b.Fatalf("open store: %v", err)
	}
	defer func() {
		if closeErr := s.Close(); closeErr != nil {
			b.Errorf("close store: %v", closeErr)
		}
	}()

	d.populate(b, s)
	b.Run("Point", func(sub *testing.B) { d.measurePoints(sub, s) })
	b.Run("Scan100", func(sub *testing.B) { d.measureScans(sub, s, 100) })
	b.Run("Scan1000", func(sub *testing.B) { d.measureScans(sub, s, 1_000) })
}

func (d benchmarkDataset) measurePoints(b *testing.B, s benchmarkStore) {
	b.StopTimer()
	rng := rand.New(rand.NewSource(benchmarkSeed))
	var points = make([]int, benchmarkPointCount)
	for i := range points {
		points[i] = rng.Intn(benchmarkKeyCount)
	}

	var latencies = make([]time.Duration, len(points))
	b.StartTimer()
	for range b.N {
		for i, key := range points {
			var query = d.mutations[key].Key
			start := time.Now()
			value, err := s.Get(query)
			latencies[i] = time.Since(start)
			if err != nil || !bytes.Equal(value, d.value(key)) {
				b.Fatalf("get key %d: length %d, error %v", key, len(value), err)
			}
		}
	}

	b.StopTimer()
	// The final iteration supplies a fixed-size sample at every benchtime.
	slices.Sort(latencies)
	b.ReportMetric(float64(latencies[(len(latencies)*50+99)/100-1].Nanoseconds()), "p50-ns")
	b.ReportMetric(float64(latencies[(len(latencies)*99+99)/100-1].Nanoseconds()), "p99-ns")
}

func (d benchmarkDataset) measureScans(b *testing.B, s benchmarkStore, width int) {
	b.StopTimer()
	rng := rand.New(rand.NewSource(benchmarkSeed))
	var starts [benchmarkScanCount]int
	for i := range starts {
		starts[i] = rng.Intn(benchmarkKeyCount - width + 1)
	}

	b.StartTimer()
	for range b.N {
		for _, start := range starts {
			if err := d.scan(s, start, start+width); err != nil {
				b.Fatalf("scan keys [%d, %d): %v", start, start+width, err)
			}
		}
	}

	b.StopTimer()
	var scansPerSecond = float64(b.N) * benchmarkScanCount / b.Elapsed().Seconds()
	b.ReportMetric(scansPerSecond, "scans/s")
	b.ReportMetric(scansPerSecond*float64(width), "keys/s")
}

func (d benchmarkDataset) scan(s benchmarkStore, start, end int) (err error) {
	var upper [benchmarkKeySize]byte
	binary.BigEndian.PutUint32(upper[:], uint32(end))
	var key = start
	if err = s.scan(d.mutations[start].Key, upper[:], func(k, v []byte) error {
		if key >= end || !bytes.Equal(k, d.mutations[key].Key) || !bytes.Equal(v, d.value(key)) {
			return fmt.Errorf("unexpected entry at key %d", key)
		}
		key++
		return nil
	}); err != nil {
		return err
	}
	if key != end {
		return fmt.Errorf("read %d entries, want %d", key-start, end-start)
	}

	return nil
}
