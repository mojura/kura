package kura

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/mojura/kura/internal/tree"
)

func newBucketCursor(s *snapshot, shard uint32, parentPrefix []byte) (out *BucketCursor, err error) {
	var c BucketCursor
	c.generation = s.generation
	c.epoch = s.epoch
	c.epochTag = s.epochTag
	c.shard = shard
	c.root = s.root
	c.childStart, c.childEnd = bucketChildBounds(parentPrefix)
	c.activeGroup = -1
	if c.iter, err = tree.MakeIterator(s.generation.read, 0, nil); err != nil {
		return nil, errors.Join(err, c.Close())
	}

	return &c, nil
}

func newTxBucketCursor(tx *Tx, parentPrefix []byte, overlay []txOverlayEntry) (out *BucketCursor, err error) {
	var c BucketCursor
	c.generation = tx.view.generation
	c.root = tx.view.root
	c.tx = tx
	c.childStart, c.childEnd = bucketChildBounds(parentPrefix)
	c.overlay = overlay
	c.activeGroup = -1
	if c.iter, err = tree.MakeIterator(tx.view.generation.read, 0, nil); err != nil {
		return nil, errors.Join(err, c.Close())
	}

	return &c, nil
}

// BucketCursor lazily iterates direct non-empty child buckets in ascending or
// descending lexicographic byte order without materializing child bucket names.
// Every positioning and stepping operation skips child bucket contents via
// O(log N) B+tree seeks. Standalone cursors release their snapshot on
// exhaustion, on an error, or when closed. Transaction-scoped cursors remain
// repositionable with First, Last, or Seek until the transaction ends or Close
// is called. Use it in one goroutine.
type BucketCursor struct {
	generation  *generation
	epoch       *readEpoch
	epochTag    uint64
	shard       uint32
	root        uint64
	tx          *Tx
	iter        tree.Iterator
	childStart  []byte
	childEnd    []byte
	overlay     []txOverlayEntry
	groups      []bucketLenGroup
	discovered  bool
	activeGroup int
	dir         iterDir
	key         []byte
	seekBuf     []byte
	err         error
	exhausted   bool
}

// First positions the cursor at the lexicographically first direct child bucket
// and returns a read-only view of its name and a nil value, or (nil, nil) when
// no child bucket exists. The returned slice is valid until the next call to
// First, Last, Seek, Next, Prev, or Close and must not be modified. Check Err
// after it returns (nil, nil).
func (c *BucketCursor) First() (key, value []byte) {
	if c.tx != nil && c.tx.closed {
		return c.stop(ErrTxClosed)
	}

	if c.generation == nil || c.err != nil {
		return nil, nil
	}

	c.exhausted = false
	c.activeGroup = -1

	if err := c.ensureGroups(); err != nil {
		return c.stop(err)
	}

	if len(c.groups) == 0 {
		return c.stop(nil)
	}

	for i := range c.groups {
		if err := c.groupFirst(&c.groups[i]); err != nil {
			return c.stop(err)
		}
	}

	c.dir = iterDirForward
	return c.selectMin()
}

// Last positions the cursor at the lexicographically last direct child bucket
// and returns a read-only view of its name and a nil value, or (nil, nil) when
// no child bucket exists. The returned slice is valid until the next call to
// First, Last, Seek, Next, Prev, or Close and must not be modified. Check Err
// after it returns (nil, nil).
func (c *BucketCursor) Last() (key, value []byte) {
	if c.tx != nil && c.tx.closed {
		return c.stop(ErrTxClosed)
	}

	if c.generation == nil || c.err != nil {
		return nil, nil
	}

	c.exhausted = false
	c.activeGroup = -1

	if err := c.ensureGroups(); err != nil {
		return c.stop(err)
	}

	if len(c.groups) == 0 {
		return c.stop(nil)
	}

	for i := range c.groups {
		if err := c.groupLast(&c.groups[i]); err != nil {
			return c.stop(err)
		}
	}

	c.dir = iterDirBackward
	return c.selectMax()
}

// Seek positions the cursor at the lexicographically smallest direct child
// bucket with name >= seek and returns a read-only view of its name and a nil
// value, or (nil, nil) when no matching child bucket exists. The returned slice
// is valid until the next call to First, Last, Seek, Next, Prev, or Close and
// must not be modified. Check Err after it returns (nil, nil).
func (c *BucketCursor) Seek(seek []byte) (key, value []byte) {
	if c.tx != nil && c.tx.closed {
		return c.stop(ErrTxClosed)
	}

	if c.generation == nil || c.err != nil {
		return nil, nil
	}

	c.exhausted = false
	c.activeGroup = -1

	if err := c.ensureGroups(); err != nil {
		return c.stop(err)
	}

	if len(c.groups) == 0 {
		return c.stop(nil)
	}

	for i := range c.groups {
		if err := c.groupSeekGTE(&c.groups[i], seek); err != nil {
			return c.stop(err)
		}
	}

	c.dir = iterDirForward
	return c.selectMin()
}

// Next advances to the next direct child bucket in ascending lexicographic
// order and returns a read-only view of its name and a nil value, or (nil, nil)
// when scanning ends. Calling Next on a newly created cursor positions at the
// first child bucket. The returned slice is valid until the next call to First,
// Last, Seek, Next, Prev, or Close and must not be modified. Check Err after it
// returns (nil, nil).
func (c *BucketCursor) Next() (key, value []byte) {
	if c.tx != nil && c.tx.closed {
		return c.stop(ErrTxClosed)
	}

	if c.generation == nil || c.err != nil || c.exhausted {
		return nil, nil
	}

	switch c.dir {
	case iterDirNone:
		return c.First()

	case iterDirForward:
		if err := c.groupSeekGT(&c.groups[c.activeGroup], c.key); err != nil {
			return c.stop(err)
		}

		return c.selectMin()

	default:
		for i := range c.groups {
			if err := c.groupSeekGT(&c.groups[i], c.key); err != nil {
				return c.stop(err)
			}
		}

		c.dir = iterDirForward
		return c.selectMin()
	}
}

// Prev moves to the previous direct child bucket in descending lexicographic
// order and returns a read-only view of its name and a nil value, or (nil, nil)
// when scanning ends. The returned slice is valid until the next call to First,
// Last, Seek, Next, Prev, or Close and must not be modified. Check Err after it
// returns (nil, nil).
func (c *BucketCursor) Prev() (key, value []byte) {
	if c.tx != nil && c.tx.closed {
		return c.stop(ErrTxClosed)
	}

	if c.generation == nil || c.err != nil || c.exhausted {
		return nil, nil
	}

	switch c.dir {
	case iterDirNone:
		return c.stop(nil)

	case iterDirBackward:
		if err := c.groupSeekLT(&c.groups[c.activeGroup], c.key); err != nil {
			return c.stop(err)
		}

		return c.selectMax()

	default:
		for i := range c.groups {
			if err := c.groupSeekLT(&c.groups[i], c.key); err != nil {
				return c.stop(err)
			}
		}

		c.dir = iterDirBackward
		return c.selectMax()
	}
}

// Err reports an error encountered while scanning.
func (c *BucketCursor) Err() (err error) {
	return c.err
}

// Close releases the pinned snapshot early. It is safe to call more than once.
func (c *BucketCursor) Close() (err error) {
	if c.epoch != nil {
		err = c.epoch.release(c.shard, c.epochTag)
	}

	c.generation = nil
	c.epoch = nil
	c.epochTag = 0
	c.shard = 0
	c.root = 0
	c.tx = nil
	c.iter = tree.Iterator{}
	c.childStart, c.childEnd = nil, nil
	c.overlay = nil
	c.groups = nil
	c.discovered = false
	c.activeGroup = -1
	c.dir = iterDirNone
	c.key = nil
	c.seekBuf = nil
	c.exhausted = false
	return err
}

func (c *BucketCursor) ensureGroups() (err error) {
	if c.discovered {
		return nil
	}

	c.discovered = true
	var seek = c.childStart
	for {
		var raw []byte
		if raw, err = c.firstRawKeyInRange(seek, c.childEnd); err != nil {
			return err
		}

		if raw == nil {
			return nil
		}

		var (
			rest       = raw[len(c.childStart):]
			nameLen, n = binary.Uvarint(rest)
		)

		if n <= 0 || nameLen > uint64(len(rest)-n) {
			return fmt.Errorf("invalid bucket key framing")
		}

		var (
			prefix = bytes.Clone(raw[:len(c.childStart)+n])
			end    = prefixEnd(prefix)
		)

		c.groups = append(c.groups, bucketLenGroup{
			nameLen: int(nameLen),
			prefix:  prefix,
			end:     end,
		})

		if end == nil || (c.childEnd != nil && bytes.Compare(end, c.childEnd) >= 0) {
			return nil
		}

		seek = end
	}
}

func (c *BucketCursor) selectMin() (key, value []byte) {
	var best = -1
	for i := range c.groups {
		if !c.groups[i].hasCur {
			continue
		}

		if best < 0 || bytes.Compare(c.groups[i].cur, c.groups[best].cur) < 0 {
			best = i
		}
	}

	if best < 0 {
		return c.stop(nil)
	}

	return c.setCurrent(best)
}

func (c *BucketCursor) selectMax() (key, value []byte) {
	var best = -1
	for i := range c.groups {
		if !c.groups[i].hasCur {
			continue
		}

		if best < 0 || bytes.Compare(c.groups[i].cur, c.groups[best].cur) > 0 {
			best = i
		}
	}

	if best < 0 {
		return c.stop(nil)
	}

	return c.setCurrent(best)
}

func (c *BucketCursor) setCurrent(groupIdx int) (key, value []byte) {
	c.activeGroup = groupIdx
	if c.key == nil {
		c.key = []byte{}
	}

	c.key = append(c.key[:0], c.groups[groupIdx].cur...)
	return c.key, nil
}

func (c *BucketCursor) groupFirst(g *bucketLenGroup) (err error) {
	var raw []byte
	if raw, err = c.firstRawKeyInRange(g.prefix, g.end); err != nil {
		return err
	}

	return setGroupName(g, raw)
}

func (c *BucketCursor) groupLast(g *bucketLenGroup) (err error) {
	var raw []byte
	if raw, err = c.lastRawKeyInRange(g.prefix, g.end); err != nil {
		return err
	}

	return setGroupName(g, raw)
}

func (c *BucketCursor) groupSeekGTE(g *bucketLenGroup, target []byte) (err error) {
	if len(target) == 0 {
		return c.groupFirst(g)
	}

	if len(target) <= g.nameLen {
		c.seekBuf = append(append(c.seekBuf[:0], g.prefix...), target...)
		var raw []byte
		if raw, err = c.firstRawKeyInRange(c.seekBuf, g.end); err != nil {
			return err
		}

		return setGroupName(g, raw)
	}

	if g.nameLen == 0 {
		g.hasCur = false
		return nil
	}

	var ok bool
	c.seekBuf, ok = appendNextPrefix(c.seekBuf, g.prefix, target[:g.nameLen])
	if !ok {
		g.hasCur = false
		return nil
	}

	var raw []byte
	if raw, err = c.firstRawKeyInRange(c.seekBuf, g.end); err != nil {
		return err
	}

	return setGroupName(g, raw)
}

func (c *BucketCursor) groupSeekGT(g *bucketLenGroup, cur []byte) (err error) {
	if len(cur) < g.nameLen {
		return c.groupSeekGTE(g, cur)
	}

	if g.nameLen == 0 {
		g.hasCur = false
		return nil
	}

	var ok bool
	c.seekBuf, ok = appendNextPrefix(c.seekBuf, g.prefix, cur[:g.nameLen])
	if !ok {
		g.hasCur = false
		return nil
	}

	var raw []byte
	if raw, err = c.firstRawKeyInRange(c.seekBuf, g.end); err != nil {
		return err
	}

	return setGroupName(g, raw)
}

func (c *BucketCursor) groupSeekLT(g *bucketLenGroup, cur []byte) (err error) {
	if len(cur) == 0 {
		g.hasCur = false
		return nil
	}

	if g.nameLen == 0 {
		return c.groupLast(g)
	}

	if len(cur) <= g.nameLen {
		c.seekBuf = append(append(c.seekBuf[:0], g.prefix...), cur...)
		var raw []byte
		if raw, err = c.lastRawKeyInRange(g.prefix, c.seekBuf); err != nil {
			return err
		}

		return setGroupName(g, raw)
	}

	var ok bool
	c.seekBuf, ok = appendNextPrefix(c.seekBuf, g.prefix, cur[:g.nameLen])
	if !ok {
		return c.groupLast(g)
	}

	var raw []byte
	if raw, err = c.lastRawKeyInRange(g.prefix, c.seekBuf); err != nil {
		return err
	}

	return setGroupName(g, raw)
}

func (c *BucketCursor) firstRawKeyInRange(start, end []byte) (raw []byte, err error) {
	if end != nil && bytes.Compare(start, end) >= 0 {
		return nil, nil
	}

	if err = c.iter.Seek(c.root, start); err != nil {
		return nil, err
	}

	if len(c.overlay) == 0 {
		var (
			entry tree.Entry
			found bool
		)

		if entry, found, err = c.iter.Next(); err != nil || !found {
			return nil, err
		}

		if end != nil && bytes.Compare(entry.Key, end) >= 0 {
			return nil, nil
		}

		return entry.Key, nil
	}

	var (
		ovIdx     = findOverlayIndex(c.overlay, start)
		baseEntry tree.Entry
		baseValid bool
		baseDone  bool
	)

	for {
		if !baseValid && !baseDone {
			var found bool
			if baseEntry, found, err = c.iter.Next(); err != nil {
				return nil, err
			}

			switch {
			case !found || (end != nil && bytes.Compare(baseEntry.Key, end) >= 0):
				baseDone = true
			default:
				baseValid = true
			}
		}

		var hasOv = ovIdx < len(c.overlay) && (end == nil || bytes.Compare(c.overlay[ovIdx].key, end) < 0)
		switch {
		case !baseValid && !hasOv:
			return nil, nil

		case baseValid && (!hasOv || bytes.Compare(baseEntry.Key, c.overlay[ovIdx].key) < 0):
			return baseEntry.Key, nil

		default:
			var ov = c.overlay[ovIdx]
			ovIdx++
			if baseValid && bytes.Equal(baseEntry.Key, ov.key) {
				baseValid = false
			}

			if ov.remove {
				continue
			}

			return ov.key, nil
		}
	}
}

func (c *BucketCursor) lastRawKeyInRange(start, end []byte) (raw []byte, err error) {
	if end != nil && bytes.Compare(start, end) >= 0 {
		return nil, nil
	}

	switch end != nil {
	case true:
		err = c.iter.Seek(c.root, end)
	default:
		err = c.iter.SeekLast(c.root)
	}
	if err != nil {
		return nil, err
	}

	if len(c.overlay) == 0 {
		var (
			entry tree.Entry
			found bool
		)

		if entry, found, err = c.iter.Prev(); err != nil || !found {
			return nil, err
		}

		if bytes.Compare(entry.Key, start) < 0 {
			return nil, nil
		}

		return entry.Key, nil
	}

	var ovIdx int
	switch end != nil {
	case true:
		ovIdx = findOverlayIndex(c.overlay, end)
	default:
		ovIdx = len(c.overlay)
	}

	var (
		baseEntry tree.Entry
		baseValid bool
		baseDone  bool
	)

	for {
		if !baseValid && !baseDone {
			var found bool
			if baseEntry, found, err = c.iter.Prev(); err != nil {
				return nil, err
			}

			switch {
			case !found || bytes.Compare(baseEntry.Key, start) < 0:
				baseDone = true
			default:
				baseValid = true
			}
		}

		var hasOv = ovIdx > 0 && bytes.Compare(c.overlay[ovIdx-1].key, start) >= 0
		switch {
		case !baseValid && !hasOv:
			return nil, nil

		case baseValid && (!hasOv || bytes.Compare(baseEntry.Key, c.overlay[ovIdx-1].key) > 0):
			return baseEntry.Key, nil

		default:
			ovIdx--
			var ov = c.overlay[ovIdx]
			if baseValid && bytes.Equal(baseEntry.Key, ov.key) {
				baseValid = false
			}

			if ov.remove {
				continue
			}

			return ov.key, nil
		}
	}
}

func (c *BucketCursor) stop(err error) (key, value []byte) {
	if err == nil && c.tx != nil {
		c.exhausted = true
		c.dir = iterDirNone
		c.activeGroup = -1
		return nil, nil
	}

	c.err = errors.Join(err, c.Close())
	return nil, nil
}
