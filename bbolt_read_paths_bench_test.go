//go:build bbolt

package kura

import "testing"

// BenchmarkBoltReadPaths gives the same verified read workloads a bbolt reference.
func BenchmarkBoltReadPaths(b *testing.B) {
	benchmarkReadPaths(b, openBoltBenchmark)
}
