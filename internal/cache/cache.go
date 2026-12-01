package cache

import (
	"github.com/mojura/kura/internal/disk"

	"container/list"
	"sync"
	"sync/atomic"
)

type cacheBucket []*cacheFrame

// NewCache wraps a reader of immutable pages with a bounded SIEVE cache.
func NewCache(load func(uint64) (*disk.Page, error), capacity int) (c *Cache) {
	return &Cache{load: load, buckets: make([]atomic.Pointer[cacheBucket], max(0, capacity))}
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
	var frames cacheBucket
	if previous := b.Load(); previous != nil {
		frames = make(cacheBucket, 0, len(*previous)+1)
		frames = append(frames, (*previous)...)
	}

	frames = append(frames, f)
	b.Store(&frames)
	c.order.PushFront(f)
}

func (c *Cache) remove(f *cacheFrame) {
	b := c.bucket(f.offset)
	var previous = *b.Load()
	if len(previous) == 1 {
		b.Store(nil)
		return
	}

	var frames = make(cacheBucket, 0, len(previous)-1)
	for _, entry := range previous {
		if entry != f {
			frames = append(frames, entry)
		}
	}

	b.Store(&frames)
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
		return true
	}

	return false
}
