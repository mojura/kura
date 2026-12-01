package cache

import (
	"github.com/mojura/kura/internal/disk"

	"errors"
	"io"
	"sync"
	"testing"
)

func Test_Cache_evict(t *testing.T) {
	d := makeCacheTestDisk(t, 6)
	c := NewCache(d.Read, 3)

	for i := 0; i < 3; i++ {
		readCacheTestPage(t, c, i)
	}

	// Visiting page 0 grants a second chance. The miss evicts page 1 and
	// leaves the hand at page 2, which is the next candidate.
	readCacheTestPage(t, c, 0)
	readCacheTestPage(t, c, 3)
	assertCacheResidents(t, c, []int{0, 2, 3})
	readCacheTestPage(t, c, 4)
	assertCacheResidents(t, c, []int{0, 3, 4})

	// Protect all frames once. The hand wraps and revisits its first candidate.
	for _, i := range []int{0, 3, 4} {
		readCacheTestPage(t, c, i)
	}

	readCacheTestPage(t, c, 5)
	assertCacheResidents(t, c, []int{0, 4, 5})
}

func Test_Cache_Read(t *testing.T) {
	d := makeCacheTestDisk(t, 2)
	c := NewCache(d.Read, 1)
	first := readCacheTestPage(t, c, 0)
	if duplicate := readCacheTestPage(t, c, 0); first != duplicate {
		t.Fatal("cached read returned a different page")
	}

	readCacheTestPage(t, c, 1)
	if first[0] != 1 {
		t.Fatal("eviction changed page content held by a reader")
	}

	if _, err := c.Read(disk.DataStart + 2*disk.PageSize); !errors.Is(err, io.EOF) {
		t.Fatalf("uncached read beyond EOF error = %v, want %v", err, io.EOF)
	}

	assertCacheResidents(t, c, []int{1})
}

func Test_Cache_ReadDuringInsertion(t *testing.T) {
	d := makeCacheTestDisk(t, 2)
	c := NewCache(d.Read, 1)
	readCacheTestPage(t, c, 0)
	c.mu.Lock()
	readCacheTestPage(t, c, 0)
	readCacheTestPage(t, c, 1)
	c.mu.Unlock()
	assertCacheResidents(t, c, []int{0})
}

func Test_Cache_concurrentReads(t *testing.T) {
	const pages = 24
	d := makeCacheTestDisk(t, pages)
	c := NewCache(d.Read, 7)
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 256; i++ {
				var index = (worker + i) % pages
				var offset = uint64(disk.DataStart + index*disk.PageSize)
				p, err := c.Read(offset)
				if err != nil {
					t.Error(err)
					return
				}
				if p[0] != byte(index+1) {
					t.Errorf("page %d begins with %d, want %d", index, p[0], index+1)
					return
				}
			}
		}()
	}

	wg.Wait()
	if c.order.Len() > 7 {
		t.Errorf("cache retained %d frames, capacity is 7", c.order.Len())
	}
}
