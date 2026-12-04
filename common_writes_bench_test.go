package kura

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/mojura/kura/internal/tree"
)

const durableBatchSize = 1_000

// BenchmarkKuraDurableWrites measures durable single-key Put and 1,000-key
// Batch/Apply commits on Kura under SyncFull (default) and SyncNormal.
func BenchmarkKuraDurableWrites(b *testing.B) {
	var modes = []struct {
		name string
		mode SyncMode
	}{
		{name: "SyncFull", mode: SyncFull},
		{name: "SyncNormal", mode: SyncNormal},
	}

	for _, tc := range modes {
		b.Run(tc.name, func(b *testing.B) {
			benchmarkKuraWrites(b, Options{SyncMode: tc.mode})
		})
	}
}

func benchmarkKuraWrites(b *testing.B, options Options) {
	b.Run("SinglePut", func(b *testing.B) {
		var (
			s   *Store
			err error
		)

		if s, err = NewStoreWithOptions(b.TempDir(), options); err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() {
			if closeErr := s.Close(); closeErr != nil {
				b.Error(closeErr)
			}
		})

		var (
			val = bytes.Repeat([]byte{0x1f}, benchmarkInlineSize)
			key [benchmarkKeySize]byte
		)

		b.ResetTimer()
		for i := range b.N {
			binary.BigEndian.PutUint32(key[:], uint32(i))
			if err = s.Put(key[:], val); err != nil {
				b.Fatal(err)
			}
		}

		b.StopTimer()
		b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "ops/s")
	})

	b.Run("Batch1000", func(b *testing.B) {
		var (
			s   *Store
			err error
		)

		if s, err = NewStoreWithOptions(b.TempDir(), options); err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() {
			if closeErr := s.Close(); closeErr != nil {
				b.Error(closeErr)
			}
		})

		var (
			inline   = bytes.Repeat([]byte{0x1f}, benchmarkInlineSize)
			external = bytes.Repeat([]byte{0x2f}, benchmarkLogSize)
			batch    = NewBatch()
			key      [benchmarkKeySize]byte
		)

		b.ResetTimer()
		for i := range b.N {
			batch.Reset()
			var base = i * durableBatchSize
			for j := range durableBatchSize {
				var k = base + j
				binary.BigEndian.PutUint32(key[:], uint32(k))
				switch k % 2 {
				case 0:
					batch.Put(key[:], inline)
				default:
					batch.Put(key[:], external)
				}
			}

			if err = s.Apply(batch); err != nil {
				b.Fatal(err)
			}
		}

		b.StopTimer()
		b.ReportMetric(float64(b.N)*durableBatchSize/b.Elapsed().Seconds(), "keys/s")
	})
}

func benchmarkDurableWrites(b *testing.B, open benchmarkOpener) {
	b.Run("SinglePut", func(b *testing.B) {
		var (
			s   benchmarkStore
			err error
		)

		if s, err = open(b.TempDir()); err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() {
			if closeErr := s.Close(); closeErr != nil {
				b.Error(closeErr)
			}
		})

		var (
			val = bytes.Repeat([]byte{0x1f}, benchmarkInlineSize)
			key [benchmarkKeySize]byte
			mut = []tree.Mutation{{Key: key[:], Value: val}}
		)

		b.ResetTimer()
		for i := range b.N {
			binary.BigEndian.PutUint32(key[:], uint32(i))
			if err = s.write(mut); err != nil {
				b.Fatal(err)
			}
		}

		b.StopTimer()
		b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "ops/s")
	})

	b.Run("Batch1000", func(b *testing.B) {
		var (
			s   benchmarkStore
			err error
		)

		if s, err = open(b.TempDir()); err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() {
			if closeErr := s.Close(); closeErr != nil {
				b.Error(closeErr)
			}
		})

		var (
			inline   = bytes.Repeat([]byte{0x1f}, benchmarkInlineSize)
			external = bytes.Repeat([]byte{0x2f}, benchmarkLogSize)
			keys     = make([][benchmarkKeySize]byte, durableBatchSize)
			muts     = make([]tree.Mutation, durableBatchSize)
		)

		for j := range durableBatchSize {
			muts[j].Key = keys[j][:]
		}

		b.ResetTimer()
		for i := range b.N {
			var base = i * durableBatchSize
			for j := range durableBatchSize {
				var k = base + j
				binary.BigEndian.PutUint32(keys[j][:], uint32(k))
				switch k % 2 {
				case 0:
					muts[j].Value = inline
				default:
					muts[j].Value = external
				}
			}

			if err = s.write(muts); err != nil {
				b.Fatal(err)
			}
		}

		b.StopTimer()
		b.ReportMetric(float64(b.N)*durableBatchSize/b.Elapsed().Seconds(), "keys/s")
	})
}
