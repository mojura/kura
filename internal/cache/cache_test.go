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

func Test_Cache_ConcurrentReadAndInvalidate(t *testing.T) {
	const pageCount = 32
	var (
		mu       sync.RWMutex
		versions [pageCount]byte
	)

	for i := range versions {
		versions[i] = 1
	}

	var c = NewCache(func(offset uint64) (*disk.Page, error) {
		var idx = int((offset - disk.DataStart) / disk.PageSize)
		mu.RLock()
		var ver = versions[idx]
		mu.RUnlock()

		var p = new(disk.Page)
		p[0] = byte(idx)
		p[1] = ver
		return p, nil
	}, 12)

	var (
		stop = make(chan struct{})
		wg   sync.WaitGroup
	)

	// Readers continuously read pages not currently being invalidated/rewritten,
	// exercising lock-free bucket lookups and TryLock insertions concurrently with Invalidate.
	for r := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}

				// Readers access [16..31] concurrently while the writer rotates and
				// invalidates [0..15] across shared buckets.
				var idx = 16 + (id+i)%16
				var off = uint64(disk.DataStart + idx*disk.PageSize)
				var p, err = c.Read(off)
				if err != nil {
					t.Errorf("Read(%d): %v", idx, err)
					return
				}
				if p[0] != byte(idx) || p[1] != 1 {
					t.Errorf("Read(%d) got (%d, %d), want (%d, 1)", idx, p[0], p[1], idx)
					return
				}
			}
		}(r)
	}

	for round := byte(2); round <= 25; round++ {
		var offsets = make([]uint64, 16)
		for i := range 16 {
			offsets[i] = uint64(disk.DataStart + i*disk.PageSize)
		}

		c.Invalidate(offsets)

		mu.Lock()
		for i := range 16 {
			versions[i] = round
		}

		mu.Unlock()

		for i := range 16 {
			var p, err = c.Read(offsets[i])
			if err != nil {
				close(stop)
				wg.Wait()
				t.Fatal(err)
			}
			if p[0] != byte(i) || p[1] != round {
				close(stop)
				wg.Wait()
				t.Fatalf("after Invalidate(%d) round %d: got (%d, %d)", i, round, p[0], p[1])
			}
		}
	}

	close(stop)
	wg.Wait()
}

func Test_Cache_ZeroCapacity(t *testing.T) {
	var tests = []struct {
		name     string
		capacity int
	}{
		{name: "zero", capacity: 0},
		{name: "negative", capacity: -4},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				loads int
				want  = errors.New("load failed")
			)

			var c = NewCache(func(offset uint64) (*disk.Page, error) {
				loads++
				if offset == disk.DataStart+disk.PageSize {
					return nil, want
				}

				var p = new(disk.Page)
				p[0] = 7
				return p, nil
			}, tt.capacity)

			if len(c.buckets) != 0 {
				t.Fatalf("buckets len = %d, want 0", len(c.buckets))
			}

			var first, err = c.Read(disk.DataStart)
			if err != nil || first[0] != 7 {
				t.Fatalf("first Read = (%v, %v), want page[0]=7", first, err)
			}

			var second *disk.Page
			if second, err = c.Read(disk.DataStart); err != nil || second[0] != 7 {
				t.Fatalf("second Read = (%v, %v), want page[0]=7", second, err)
			}

			if loads != 2 {
				t.Fatalf("loads = %d, want 2 (uncached)", loads)
			}

			if _, err = c.Read(disk.DataStart + disk.PageSize); !errors.Is(err, want) {
				t.Fatalf("error Read = %v, want %v", err, want)
			}

			c.Invalidate([]uint64{disk.DataStart})
			c.Invalidate(nil)
		})
	}
}

func Test_Cache_InvalidateEmpty(t *testing.T) {
	var (
		d = makeCacheTestDisk(t, 2)
		c = NewCache(d.Read, 2)
	)

	// Invalidating on an empty cache returns early without error.
	c.Invalidate([]uint64{disk.DataStart})

	readCacheTestPage(t, c, 0)
	readCacheTestPage(t, c, 1)

	// Empty and nil slices leave existing entries intact.
	c.Invalidate(nil)
	c.Invalidate([]uint64{})
	assertCacheResidents(t, c, []int{0, 1})
}
