package kura

import (
	"bytes"
	"encoding/binary"
	"errors"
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
	b.Run("SequentialWrite", func(sub *testing.B) {
		sub.StopTimer()
		var d = makeBenchmarkDataset(false)
		d.measureWrites(sub)
	})
	b.Run("RandomWrite", func(sub *testing.B) {
		sub.StopTimer()
		var d = makeBenchmarkDataset(true)
		d.measureWrites(sub)
	})
	b.Run("Read", func(sub *testing.B) {
		sub.StopTimer()
		var d = makeBenchmarkDataset(false)
		d.measureReads(sub)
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

func (d benchmarkDataset) populate(b *testing.B, s *Store) {
	b.Helper()
	for start := 0; start < len(d.mutations); start += benchmarkBatchSize {
		var end = min(start+benchmarkBatchSize, len(d.mutations))
		if err := s.write(d.mutations[start:end]); err != nil {
			b.Fatalf("write keys at workload positions [%d, %d): %v", start, end, err)
		}
	}
}

func (d benchmarkDataset) measureWrites(b *testing.B) {
	var dir = filepath.Join(b.TempDir(), "store")
	var indexBytes, logBytes int64
	for range b.N {
		indexBytes, logBytes = d.measureWrite(b, dir)
	}

	const rawBytes = benchmarkKeyCount*benchmarkKeySize + benchmarkKeyCount/2*(benchmarkInlineSize+benchmarkLogSize)
	b.ReportMetric(float64(b.N)*benchmarkKeyCount/b.Elapsed().Seconds(), "writes/s")
	b.ReportMetric(float64(indexBytes), "index-B")
	b.ReportMetric(float64(logBytes), "log-B")
	b.ReportMetric(rawBytes, "raw-B")
	b.ReportMetric(100*float64(indexBytes)/rawBytes, "index/raw-%")
}

func (d benchmarkDataset) measureWrite(b *testing.B, dir string) (indexBytes, logBytes int64) {
	s, err := NewStore(dir)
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

	var generationDir = s.live.Load().generation.dir
	index, err := os.Stat(filepath.Join(generationDir, indexFile))
	if err != nil {
		b.Fatalf("stat benchmark index: %v", err)
	}
	log, err := os.Stat(filepath.Join(generationDir, valueFile))
	if err != nil {
		b.Fatalf("stat benchmark value log: %v", err)
	}

	return index.Size(), log.Size()
}

func (d benchmarkDataset) measureReads(b *testing.B) {
	s, err := NewStore(b.TempDir())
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

func (d benchmarkDataset) measurePoints(b *testing.B, s *Store) {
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

func (d benchmarkDataset) measureScans(b *testing.B, s *Store, width int) {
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

func (d benchmarkDataset) scan(s *Store, start, end int) (err error) {
	var upper [benchmarkKeySize]byte
	binary.BigEndian.PutUint32(upper[:], uint32(end))
	it, err := s.Scan(d.mutations[start].Key, upper[:])
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, it.Close()) }()

	var key = start
	for it.Next() {
		if key >= end || !bytes.Equal(it.Key(), d.mutations[key].Key) || !bytes.Equal(it.Value(), d.value(key)) {
			return fmt.Errorf("unexpected entry at key %d", key)
		}
		key++
	}

	if err = it.Err(); err != nil {
		return err
	}
	if key != end {
		return fmt.Errorf("read %d entries, want %d", key-start, end-start)
	}

	return nil
}
