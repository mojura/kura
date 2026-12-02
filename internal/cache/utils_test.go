package cache

import (
	"path/filepath"
	"testing"

	"github.com/mojura/kura/internal/disk"
)

func makeCacheTestDisk(t testing.TB, count int) (d *disk.File) {
	t.Helper()
	var err error
	if d, err = disk.NewFile(filepath.Join(t.TempDir(), "index"), true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := d.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	var packed = make([]byte, count*disk.PageSize)
	for i := 0; i < count; i++ {
		packed[i*disk.PageSize] = byte(i + 1)
	}

	if err = d.Commit(disk.DataStart, packed); err != nil {
		t.Fatal(err)
	}

	return d
}

func checkBenchmarkPage(b *testing.B, read func(uint64) (*disk.Page, error), i int) {
	p, err := read(uint64(disk.DataStart + i*disk.PageSize))
	if err != nil || p[0] != byte(i+1) {
		b.Helper()
		b.Errorf("read page %d: %v", i, err)
	}
}

func readCacheTestPage(t *testing.T, c *Cache, index int) (p *disk.Page) {
	t.Helper()
	var err error
	if p, err = c.Read(uint64(disk.DataStart + index*disk.PageSize)); err != nil {
		t.Fatal(err)
	}

	if p[0] != byte(index+1) {
		t.Fatalf("page %d begins with %d, want %d", index, p[0], index+1)
	}

	return p
}

func assertCacheResidents(t *testing.T, c *Cache, want []int) {
	t.Helper()
	if c.order.Len() != len(want) {
		t.Fatalf("cache holds %d pages, want %d", c.order.Len(), len(want))
	}

	for _, i := range want {
		if c.lookup(uint64(disk.DataStart+i*disk.PageSize)) == nil {
			t.Errorf("page %d is missing from cache", i)
		}
	}
}
