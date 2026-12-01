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
				got, readErr := log.Read(key, ref)
				if readErr != nil || !bytes.Equal(got, value) {
					b.Fatalf("read value: length %d, error %v", len(got), readErr)
				}
			}
		})
	}
}
