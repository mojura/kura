package valuelog

import (
	"bytes"
	"testing"
)

// BenchmarkLog_Read measures warm positioned reads across record sizes.
func BenchmarkLog_Read(b *testing.B) {
	var cases = []struct {
		name        string
		keyLength   int
		valueLength int
	}{
		{"EmptyKey65", 0, 65},
		{"SmallSizeClass", 4, 76},
		{"MediumSizeClass", 8, 248},
		{"Value512", 4, 512},
		{"Payload512", 4, 508},
		{"Record1024", 16, 998},
		{"Record1025", 16, 999},
		{"LongKey", 1_971, 65},
		{"Record4096", 32, 4_054},
		{"Record4097", 32, 4_055},
		{"LargeValue", 32, 65_536},
	}

	for _, tt := range cases {
		b.Run(tt.name, func(b *testing.B) {
			var key = bytes.Repeat([]byte{'k'}, tt.keyLength)
			var value = bytes.Repeat([]byte{1}, tt.valueLength)
			var log = openTestLog(b)
			ref, err := log.Append(key, value)
			if err != nil {
				b.Fatal(err)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				got, readErr := log.Read(key, ref, false)
				if readErr != nil || !bytes.Equal(got, value) {
					b.Fatalf("read value: length %d, error %v", len(got), readErr)
				}
			}
		})
	}
}

// BenchmarkLog_PositionedPair isolates the read cost of a verified physical
// pair. Both variants read the same bytes and verify the same payloads.
func BenchmarkLog_PositionedPair(b *testing.B) {
	const recordSize = HeaderSize + 4 + 512
	var log = openTestLog(b)
	var value = bytes.Repeat([]byte{'v'}, 512)
	var first, err = log.Append([]byte("one!"), value)
	if err != nil {
		b.Fatal(err)
	}
	var second Ref
	if second, err = log.Append([]byte("two!"), value); err != nil {
		b.Fatal(err)
	}
	if first.Offset+recordSize != second.Offset {
		b.Fatal("expected adjacent records")
	}

	for _, test := range []struct {
		name  string
		reads int
	}{{"Individual", 2}, {"Contiguous", 1}} {
		b.Run(test.name, func(b *testing.B) {
			var data [2 * recordSize]byte
			var size = len(data) / test.reads
			for range b.N {
				for start := 0; start < len(data); start += size {
					if _, err := log.file.ReadAt(data[start:start+size], int64(first.Offset)+int64(start)); err != nil {
						b.Fatal(err)
					}
				}

				if !bytes.Equal(data[HeaderSize+4:recordSize], value) || !bytes.Equal(data[recordSize+HeaderSize+4:], value) {
					b.Fatal("unexpected payload bytes")
				}
			}
		})
	}
}

// BenchmarkLog_ReadMapped measures warm mapped reads across record sizes.
func BenchmarkLog_ReadMapped(b *testing.B) {
	var cases = []struct {
		name           string
		keyLength      int
		valueLength    int
		verifyChecksum bool
	}{
		{"Value512_Unverified", 4, 512, false},
		{"Value512_Verified", 4, 512, true},
		{"Record4096_Unverified", 32, 4_054, false},
		{"Record65536_Unverified", 32, 65_494, false},
	}

	for _, tt := range cases {
		b.Run(tt.name, func(b *testing.B) {
			var (
				key   = bytes.Repeat([]byte{'k'}, tt.keyLength)
				value = bytes.Repeat([]byte{1}, tt.valueLength)
				log   = openTestLog(b)
			)

			ref, err := log.Append(key, value)
			if err != nil {
				b.Fatal(err)
			}

			padLogTo(b, log, segmentSize)
			if segmentCount(log) != 1 {
				b.Fatalf("mapped segments = %d, want 1", segmentCount(log))
			}

			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				got, readErr := log.Read(key, ref, tt.verifyChecksum)
				if readErr != nil || !bytes.Equal(got, value) {
					b.Fatalf("read value: length %d, error %v", len(got), readErr)
				}
			}
		})
	}
}
