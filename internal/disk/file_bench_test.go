package disk

import (
	"path/filepath"
	"testing"
	"time"
)

// BenchmarkIndexWriteStages isolates the positioned writes and syncs of an
// index publication without timing tree encoding or value-log work.
func BenchmarkIndexWriteStages(b *testing.B) {
	var tests = []struct {
		name  string
		pages int
	}{
		{name: "Small", pages: 1},
		{name: "Ordered", pages: 74},
		{name: "Shuffled", pages: 2_700},
	}

	for _, tt := range tests {
		b.Run(tt.name, func(b *testing.B) { benchmarkIndexWriteStages(b, tt.pages) })
	}
}

func benchmarkIndexWriteStages(b *testing.B, count int) {
	b.Helper()
	var path = filepath.Join(b.TempDir(), "index")
	d, err := NewFile(path, true)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if closeErr := d.Close(); closeErr != nil {
			b.Error(closeErr)
		}
	})

	var (
		pages                                    = make([]byte, count*PageSize)
		begin                                    = d.NextOffset()
		slots                                    = d.metaOffset
		m                                        Metadata
		pageWrite, pageSync, metaWrite, metaSync time.Duration
	)

	for i := 0; i < len(pages); i += PageSize {
		pages[i] = 1
	}

	b.ResetTimer()
	for i := range b.N {
		start := time.Now()
		if err = d.WritePages(begin, pages); err != nil {
			b.Fatal(err)
		}
		pageWrite += time.Since(start)

		start = time.Now()
		if err = d.file.Sync(); err != nil {
			b.Fatal(err)
		}
		pageSync += time.Since(start)

		start = time.Now()
		slots = PageSize - slots
		var end = begin + uint64(len(pages))
		m = Metadata{TxID: uint64(i) + 1, Root: begin, PageCount: end / PageSize}
		var p Page
		m.encode(&p)
		if _, err = d.file.WriteAt(p[:], int64(slots)); err != nil {
			b.Fatal(err)
		}
		metaWrite += time.Since(start)

		start = time.Now()
		if err = d.file.Sync(); err != nil {
			b.Fatal(err)
		}
		metaSync += time.Since(start)
		begin = end
	}

	b.StopTimer()
	var recovered *File
	if recovered, err = NewFile(path, false); err != nil {
		b.Fatal(err)
	}
	if recovered.Metadata() != m {
		b.Errorf("recovered metadata %+v, want %+v", recovered.Metadata(), m)
	}
	if err = recovered.Close(); err != nil {
		b.Fatal(err)
	}

	var commits = float64(b.N)
	b.ReportMetric(float64(pageWrite.Nanoseconds())/commits, "page-write-ns/commit")
	b.ReportMetric(float64(pageSync.Nanoseconds())/commits, "page-sync-ns/commit")
	b.ReportMetric(float64(metaWrite.Nanoseconds())/commits, "meta-encode-write-ns/commit")
	b.ReportMetric(float64(metaSync.Nanoseconds())/commits, "meta-sync-ns/commit")
}
