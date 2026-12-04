package cache

import (
	"container/list"
	"sync"
	"sync/atomic"

	"github.com/mojura/kura/internal/disk"
)

// NewCache wraps a reader of immutable pages with a bounded SIEVE cache.
func NewCache(load func(uint64) (*disk.Page, error), capacity int) (out *Cache) {
	var c Cache
	c.load = load
	c.buckets = make([]atomic.Pointer[cacheBucket], max(0, capacity))
	return &c
}

// Cache publishes immutable hash buckets for lock-free lookups. The mutex
// serializes changes to the buckets, insertion order, and eviction hand.
type Cache struct {
	load    func(uint64) (*disk.Page, error)
	buckets []atomic.Pointer[cacheBucket]
	mu      sync.Mutex
	order   list.List
	hand    *list.Element
}

// Read returns an immutable page. A contended cache insertion is skipped.
func (c *Cache) Read(offset uint64) (p *disk.Page, err error) {
	if len(c.buckets) == 0 {
		return c.load(offset)
	}

	if f := c.lookup(offset); f != nil {
		f.visit()
		return f.data, nil
	}

	if p, err = c.load(offset); err != nil {
		return nil, err
	}

	if !c.mu.TryLock() {
		return p, nil
	}
	defer c.mu.Unlock()

	if f := c.lookup(offset); f != nil {
		f.visit()
		return f.data, nil
	}

	if c.order.Len() < len(c.buckets) || c.evict() {
		c.insert(&cacheFrame{offset: offset, data: p})
	}

	return p, nil
}

// Invalidate removes cached pages at offsets so reused page slots never serve
// stale data.
func (c *Cache) Invalidate(offsets []uint64) {
	if len(c.buckets) == 0 || len(offsets) == 0 {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.order.Len() == 0 {
		return
	}

	for _, offset := range offsets {
		var f = c.lookup(offset)
		if f == nil {
			continue
		}

		c.remove(f)
		if c.hand == f.elem {
			c.hand = f.elem.Prev()
		}

		c.order.Remove(f.elem)
		f.elem = nil
	}
}

func (c *Cache) bucket(offset uint64) (b *atomic.Pointer[cacheBucket]) {
	// Fold the upper bits of the multiplicative hash into the bucket index.
	var hash = (offset / disk.PageSize) * 0x9e3779b97f4a7c15
	return &c.buckets[(hash^hash>>32)%uint64(len(c.buckets))]
}

func (c *Cache) lookup(offset uint64) (f *cacheFrame) {
	b := c.bucket(offset).Load()
	if b == nil {
		return nil
	}

	for _, f = range *b {
		if f.offset == offset {
			return f
		}
	}

	return nil
}

func (c *Cache) insert(f *cacheFrame) {
	b := c.bucket(f.offset)
	var previous cacheBucket
	if current := b.Load(); current != nil {
		previous = *current
	}

	var frames = newCacheBucket(len(previous) + 1)
	copy(*frames, previous)
	(*frames)[len(previous)] = f
	b.Store(frames)
	f.elem = c.order.PushFront(f)
}

func (c *Cache) remove(f *cacheFrame) {
	b := c.bucket(f.offset)
	var previous = *b.Load()
	if len(previous) == 1 {
		b.Store(nil)
		return
	}

	var frames = newCacheBucket(len(previous) - 1)
	var i int
	for _, entry := range previous {
		if entry != f {
			(*frames)[i] = entry
			i++
		}
	}

	b.Store(frames)
}

func (c *Cache) evict() (evicted bool) {
	// Hits can revisit frames during eviction. Limit the work of this miss
	// to two passes and let a later miss resume from the hand if necessary.
	for probes := 0; probes < 2*c.order.Len(); probes++ {
		if c.hand == nil {
			c.hand = c.order.Back()
		}

		victim := c.hand
		c.hand = victim.Prev()
		f := victim.Value.(*cacheFrame)
		if f.visited.Swap(false) {
			continue
		}

		c.remove(f)
		c.order.Remove(victim)
		f.elem = nil
		return true
	}

	return false
}
