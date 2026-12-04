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

func Test_Cache_ReadPreservesPublishedBuckets(t *testing.T) {
	const pages = 16
	var d = makeCacheTestDisk(t, pages)
	var c = NewCache(d.Read, 2)
	var slot = c.bucket(disk.DataStart)
	var collision, other = -1, -1
	for i := 1; i < pages; i++ {
		switch {
		case c.bucket(uint64(disk.DataStart+i*disk.PageSize)) == slot:
			collision = i
		default:
			other = i
		}
	}

	if collision < 0 || other < 0 {
		t.Fatal("test pages must occupy both buckets and include a collision")
	}

	var first = readCacheTestPage(t, c, 0)
	var single = slot.Load()
	var second = readCacheTestPage(t, c, collision)
	var pair = slot.Load()
	readCacheTestPage(t, c, other)
	var remaining = slot.Load()

	if single == nil || len(*single) != 1 || (*single)[0].data != first {
		t.Fatal("insertion changed the published singleton")
	}
	if pair == nil || len(*pair) != 2 || (*pair)[0].data != first || (*pair)[1].data != second {
		t.Fatal("eviction changed the published collision bucket")
	}
	if remaining == nil || len(*remaining) != 1 || (*remaining)[0].data != second {
		t.Fatal("eviction should publish the remaining colliding page")
	}
	if first[0] != 1 {
		t.Fatal("eviction changed a page previously returned to a reader")
	}
	assertCacheResidents(t, c, []int{collision, other})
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

func Test_Cache_Invalidate(t *testing.T) {
	var version byte = 1
	var c = NewCache(func(offset uint64) (*disk.Page, error) {
		var p = new(disk.Page)
		p[0] = byte((offset-disk.DataStart)/disk.PageSize) + version
		return p, nil
	}, 3)

	// Fill cache and trigger one eviction so c.hand points at an active element.
	for i := range 4 {
		var off = uint64(disk.DataStart + i*disk.PageSize)
		if _, err := c.Read(off); err != nil {
			t.Fatal(err)
		}
	}

	if c.hand == nil {
		t.Fatal("expected non-nil eviction hand after eviction")
	}

	var handOffset = c.hand.Value.(*cacheFrame).offset
	version = 100
	c.Invalidate([]uint64{handOffset, disk.DataStart + 99*disk.PageSize})

	if c.lookup(handOffset) != nil {
		t.Fatalf("invalidated hand offset %d remained cached", handOffset)
	}
	if c.order.Len() != 2 {
		t.Fatalf("cache order length = %d, want 2", c.order.Len())
	}

	// Re-reading the invalidated offset loads the fresh page; adding another triggers eviction safely.
	p, err := c.Read(handOffset)
	if err != nil {
		t.Fatal(err)
	}
	if want := byte((handOffset-disk.DataStart)/disk.PageSize) + version; p[0] != want {
		t.Fatalf("reloaded page = %d, want %d", p[0], want)
	}

	for i := 4; i < 7; i++ {
		if _, err = c.Read(uint64(disk.DataStart + i*disk.PageSize)); err != nil {
			t.Fatal(err)
		}
	}
	if c.order.Len() != 3 {
		t.Fatalf("cache order length after refill = %d, want 3", c.order.Len())
	}
}
