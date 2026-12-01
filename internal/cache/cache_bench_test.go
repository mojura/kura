package cache

import (
	"math/rand"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/mojura/kura/internal/disk"
)

// BenchmarkCache_Read measures page access over warm files with and without
// cache residency. The load count records calls to the underlying page reader.
func BenchmarkCache_Read(b *testing.B) {
	const capacity = 4096
	for _, size := range []struct {
		name  string
		pages int
	}{{"Fit", capacity / 2}, {"Oversize", capacity * 4}} {
		b.Run(size.name, func(b *testing.B) {
			var d = makeCacheTestDisk(b, size.pages)
			for _, mode := range []string{"Sequential", "Random", "Parallel", "Disk"} {
				b.Run(mode, func(b *testing.B) {
					var access = make([]int, size.pages*4)
					rng := rand.New(rand.NewSource(1))
					for i := range access {
						access[i] = i % size.pages
						if mode == "Random" || mode == "Parallel" {
							access[i] = rng.Intn(size.pages)
						}
					}

					var loads, workers atomic.Uint64
					var c = NewCache(func(offset uint64) (*disk.Page, error) {
						loads.Add(1)
						return d.Read(offset)
					}, capacity)
					var read = c.Read
					if mode == "Disk" {
						read = d.Read
					}
					for i := range size.pages {
						checkBenchmarkPage(b, read, i)
					}

					loads.Store(0)
					b.ReportAllocs()
					b.ResetTimer()
					switch mode {
					case "Parallel":
						var stride = len(access) / runtime.GOMAXPROCS(0)
						b.RunParallel(func(pb *testing.PB) {
							var start = (int(workers.Add(1)) - 1) * stride
							for i := start; pb.Next(); i++ {
								checkBenchmarkPage(b, read, access[i%len(access)])
							}
						})
					default:
						for i := range b.N {
							checkBenchmarkPage(b, read, access[i%len(access)])
						}
					}

					b.StopTimer()
					if mode != "Disk" {
						b.ReportMetric(float64(loads.Load())/float64(b.N), "loads/op")
					}
				})
			}
		})
	}
}
