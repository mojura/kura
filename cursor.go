package kura

import (
	"bytes"
	"errors"

	"github.com/mojura/enkodo"
	"github.com/mojura/kura/internal/tree"
)

func newCursor(s *snapshot, shard uint32, start, end, prefix []byte, verifyChecksum bool) (out *Cursor, err error) {
	var c Cursor
	c.generation = s.generation
	c.epoch = s.epoch
	c.epochTag = s.epochTag
	c.shard = shard
	c.root = s.root
	c.prefix = prefix
	c.start = bytes.Clone(start)
	c.end = bytes.Clone(end)
	c.verifyChecksum = verifyChecksum
	if end != nil && bytes.Compare(start, end) >= 0 {
		return &c, c.Close()
	}

	if c.iter, err = tree.MakeIterator(s.generation.read, s.root, start); err != nil {
		return nil, errors.Join(err, c.Close())
	}

	return &c, nil
}

func newTxCursor(tx *Tx, start, end, prefix []byte, overlay []txOverlayEntry, verifyChecksum bool) (out *Cursor, err error) {
	var c Cursor
	c.generation = tx.view.generation
	c.root = tx.view.root
	c.tx = tx
	c.prefix = prefix
	c.start = bytes.Clone(start)
	c.end = bytes.Clone(end)
	c.overlay = overlay
	c.verifyChecksum = verifyChecksum
	if end != nil && bytes.Compare(start, end) >= 0 {
		return &c, c.Close()
	}

	if c.iter, err = tree.MakeIterator(tx.view.generation.read, tx.view.root, start); err != nil {
		return nil, errors.Join(err, c.Close())
	}

	return &c, nil
}

// Cursor scans an immutable snapshot in ascending or descending byte order.
// Standalone cursors release their snapshot on exhaustion, on an error, or
// when closed. Transaction-scoped cursors remain repositionable with First,
// Last, or Seek after reaching the end of their range until the transaction
// ends or Close is called. Use it in one goroutine.
type Cursor struct {
	generation     *generation
	epoch          *readEpoch
	epochTag       uint64
	shard          uint32
	root           uint64
	tx             *Tx
	iter           tree.Iterator
	prefix         []byte
	start          []byte
	end            []byte
	overlay        []txOverlayEntry
	overlayIdx     int
	baseEntry      tree.Entry
	baseValid      bool
	baseDone       bool
	dir            iterDir
	keyView        []byte
	valueView      []byte
	key            []byte
	value          []byte
	scratch        []byte
	err            error
	verifyChecksum bool
	copied         bool
	exhausted      bool
}

// First positions the cursor at the first entry within the cursor's bounds and
// returns read-only views of its key and value, or (nil, nil) when no entry is
// available. The returned slices are valid until the next call to First, Last,
// Seek, Next, Prev, or Close and must not be modified. Check Err after it
// returns (nil, nil).
func (c *Cursor) First() (key, value []byte) {
	return c.Seek(nil)
}

// Seek positions the cursor at the first entry with key >= target within the
// cursor's bounds and returns read-only views of its key and value, or
// (nil, nil) when no entry is available. The returned slices are valid until
// the next call to First, Last, Seek, Next, Prev, or Close and must not be
// modified. Check Err after it returns (nil, nil).
func (c *Cursor) Seek(seekTo []byte) (key, value []byte) {
	c.resetEntry()
	if c.tx != nil && c.tx.closed {
		return c.stop(ErrTxClosed)
	}

	if c.generation == nil || c.err != nil {
		return nil, nil
	}

	c.exhausted = false

	var (
		stackBuf [bucketKeyStackSize]byte
		target   = seekTo
	)

	if len(c.prefix) > 0 {
		target = joinPrefix(&stackBuf, c.prefix, seekTo)
	}

	if bytes.Compare(target, c.start) < 0 {
		target = c.start
	}

	if c.end != nil && bytes.Compare(target, c.end) >= 0 {
		return c.stop(nil)
	}

	var err error
	if err = c.iter.Seek(c.root, target); err != nil {
		return c.stop(err)
	}

	if len(c.overlay) > 0 {
		c.baseValid = false
		c.baseDone = false
		c.overlayIdx = findOverlayIndex(c.overlay, target)
	}

	c.dir = iterDirNone
	return c.Next()
}

// Last positions the cursor at the last entry within the cursor's bounds and
// returns read-only views of its key and value, or (nil, nil) when no entry is
// available. The returned slices are valid until the next call to First, Last,
// Seek, Next, Prev, or Close and must not be modified. Check Err after it
// returns (nil, nil).
func (c *Cursor) Last() (key, value []byte) {
	c.resetEntry()
	if c.tx != nil && c.tx.closed {
		return c.stop(ErrTxClosed)
	}

	if c.generation == nil || c.err != nil {
		return nil, nil
	}

	c.exhausted = false

	var err error
	switch c.end != nil {
	case true:
		err = c.iter.Seek(c.root, c.end)
	default:
		err = c.iter.SeekLast(c.root)
	}
	if err != nil {
		return c.stop(err)
	}

	if len(c.overlay) > 0 {
		c.baseValid = false
		c.baseDone = false
		c.overlayIdx = len(c.overlay)
	}

	c.dir = iterDirBackward
	if len(c.overlay) > 0 {
		return c.prevMerged()
	}

	return c.prevDirect()
}

// Next advances to the next entry and returns read-only views of its key and
// value, or (nil, nil) when scanning ends. The returned slices are valid until
// the next call to First, Last, Seek, Next, Prev, or Close and must not be
// modified. Check Err after it returns (nil, nil).
func (c *Cursor) Next() (key, value []byte) {
	if c.tx != nil && c.tx.closed {
		c.resetEntry()
		return c.stop(ErrTxClosed)
	}

	if c.generation == nil || c.err != nil || c.exhausted {
		c.resetEntry()
		return nil, nil
	}

	var prevKey = c.keyView
	c.resetEntry()
	if c.dir == iterDirBackward {
		if err := c.reverseToForward(prevKey); err != nil {
			return c.stop(err)
		}
	}

	c.dir = iterDirForward
	if len(c.overlay) > 0 {
		return c.nextMerged()
	}

	return c.nextDirect()
}

// Prev moves to the previous entry within the cursor's bounds and returns
// read-only views of its key and value, or (nil, nil) when scanning ends. The
// returned slices are valid until the next call to First, Last, Seek, Next,
// Prev, or Close and must not be modified. Check Err after it returns
// (nil, nil).
func (c *Cursor) Prev() (key, value []byte) {
	if c.tx != nil && c.tx.closed {
		c.resetEntry()
		return c.stop(ErrTxClosed)
	}

	if c.generation == nil || c.err != nil || c.exhausted {
		c.resetEntry()
		return nil, nil
	}

	var prevKey = c.keyView
	c.resetEntry()
	switch c.dir {
	case iterDirNone:
		return c.stop(nil)
	case iterDirForward:
		if err := c.reverseToBackward(prevKey); err != nil {
			return c.stop(err)
		}
	}

	c.dir = iterDirBackward
	if len(c.overlay) > 0 {
		return c.prevMerged()
	}

	return c.prevDirect()
}

func (c *Cursor) nextDirect() (key, value []byte) {
	var entry, found, err = c.iter.Next()
	if err != nil || !found {
		return c.stop(err)
	}

	if c.end != nil && bytes.Compare(entry.Key, c.end) >= 0 {
		return c.stop(nil)
	}

	return c.setBaseEntry(entry)
}

func (c *Cursor) prevDirect() (key, value []byte) {
	var entry, found, err = c.iter.Prev()
	if err != nil || !found {
		return c.stop(err)
	}

	if bytes.Compare(entry.Key, c.start) < 0 {
		return c.stop(nil)
	}

	return c.setBaseEntry(entry)
}

func (c *Cursor) nextMerged() (key, value []byte) {
	for {
		var err error
		if err = c.loadBase(); err != nil {
			return c.stop(err)
		}

		var (
			hasOverlay = c.overlayIdx < len(c.overlay)
			hasBase    = c.baseValid
		)

		switch {
		case !hasBase && !hasOverlay:
			return c.stop(nil)

		case hasBase && (!hasOverlay || bytes.Compare(c.baseEntry.Key, c.overlay[c.overlayIdx].key) < 0):
			var entry = c.baseEntry
			c.baseValid = false
			return c.setBaseEntry(entry)

		default:
			var ov = c.overlay[c.overlayIdx]
			c.overlayIdx++
			if hasBase && bytes.Equal(c.baseEntry.Key, ov.key) {
				c.baseValid = false
			}

			if ov.remove {
				continue
			}

			return c.setOverlayEntry(ov)
		}
	}
}

func (c *Cursor) prevMerged() (key, value []byte) {
	for {
		var err error
		if err = c.loadBasePrev(); err != nil {
			return c.stop(err)
		}

		var (
			hasOverlay = c.overlayIdx > 0
			hasBase    = c.baseValid
		)

		switch {
		case !hasBase && !hasOverlay:
			return c.stop(nil)

		case hasBase && (!hasOverlay || bytes.Compare(c.baseEntry.Key, c.overlay[c.overlayIdx-1].key) > 0):
			var entry = c.baseEntry
			c.baseValid = false
			return c.setBaseEntry(entry)

		default:
			c.overlayIdx--
			var ov = c.overlay[c.overlayIdx]
			if hasBase && bytes.Equal(c.baseEntry.Key, ov.key) {
				c.baseValid = false
			}

			if ov.remove {
				continue
			}

			return c.setOverlayEntry(ov)
		}
	}
}

func (c *Cursor) reverseToForward(prevKey []byte) (err error) {
	if len(c.overlay) == 0 {
		_, _, err = c.iter.Next()
		return err
	}

	c.baseValid = false
	c.baseDone = false
	for c.overlayIdx < len(c.overlay) && comparePrefixed(c.overlay[c.overlayIdx].key, c.prefix, prevKey) <= 0 {
		c.overlayIdx++
	}

	for {
		var (
			entry tree.Entry
			found bool
		)

		if entry, found, err = c.iter.Next(); err != nil {
			return err
		}
		if !found || (c.end != nil && bytes.Compare(entry.Key, c.end) >= 0) {
			c.baseDone = true
			return nil
		}
		if comparePrefixed(entry.Key, c.prefix, prevKey) > 0 {
			c.baseEntry = entry
			c.baseValid = true
			return nil
		}
	}
}

func (c *Cursor) reverseToBackward(prevKey []byte) (err error) {
	if len(c.overlay) == 0 {
		_, _, err = c.iter.Prev()
		return err
	}

	c.baseValid = false
	c.baseDone = false
	for c.overlayIdx > 0 && comparePrefixed(c.overlay[c.overlayIdx-1].key, c.prefix, prevKey) >= 0 {
		c.overlayIdx--
	}

	for {
		var (
			entry tree.Entry
			found bool
		)

		if entry, found, err = c.iter.Prev(); err != nil {
			return err
		}
		if !found || bytes.Compare(entry.Key, c.start) < 0 {
			c.baseDone = true
			return nil
		}
		if comparePrefixed(entry.Key, c.prefix, prevKey) < 0 {
			c.baseEntry = entry
			c.baseValid = true
			return nil
		}
	}
}

func (c *Cursor) setBaseEntry(entry tree.Entry) (key, value []byte) {
	var err error
	if c.keyView, c.valueView, err = c.generation.readEntryView(entry, &c.scratch, c.verifyChecksum); err != nil {
		return c.stop(err)
	}

	if len(c.prefix) > 0 {
		c.keyView = c.keyView[len(c.prefix):]
	}

	return c.keyView, c.valueView
}

func (c *Cursor) setOverlayEntry(ov txOverlayEntry) (key, value []byte) {
	switch ov.hasRef {
	case true:
		var err error
		if c.valueView, err = c.generation.values.ReadView(ov.key, ov.ref, &c.scratch, c.verifyChecksum); err != nil {
			return c.stop(err)
		}
	default:
		c.valueView = ov.value
	}

	c.keyView = ov.key
	if len(c.prefix) > 0 {
		c.keyView = c.keyView[len(c.prefix):]
	}

	return c.keyView, c.valueView
}

func (c *Cursor) loadBase() (err error) {
	if c.baseValid || c.baseDone {
		return nil
	}

	var (
		entry tree.Entry
		found bool
	)

	if entry, found, err = c.iter.Next(); err != nil {
		return err
	}
	if !found || (c.end != nil && bytes.Compare(entry.Key, c.end) >= 0) {
		c.baseDone = true
		return nil
	}

	c.baseEntry = entry
	c.baseValid = true
	return nil
}

func (c *Cursor) loadBasePrev() (err error) {
	if c.baseValid || c.baseDone {
		return nil
	}

	var (
		entry tree.Entry
		found bool
	)

	if entry, found, err = c.iter.Prev(); err != nil {
		return err
	}
	if !found || bytes.Compare(entry.Key, c.start) < 0 {
		c.baseDone = true
		return nil
	}

	c.baseEntry = entry
	c.baseValid = true
	return nil
}

// KeyView returns a read-only view of the key at the current entry. The slice
// is valid until the next call to First, Last, Seek, Next, Prev, or Close and
// must not be modified.
func (c *Cursor) KeyView() (key []byte) {
	return c.keyView
}

// ValueView returns a read-only view of the value at the current entry. The
// slice is valid until the next call to First, Last, Seek, Next, Prev, or
// Close and must not be modified.
func (c *Cursor) ValueView() (value []byte) {
	return c.valueView
}

// Key returns a caller-owned copy of the key at the current entry, or nil
// before First, Last, Seek, or Next succeeds or after scanning ends.
func (c *Cursor) Key() (key []byte) {
	if c.keyView == nil && c.valueView == nil {
		return nil
	}
	if !c.copied {
		c.materialize()
	}

	return c.key
}

// Value returns a caller-owned copy of the value at the current entry, or nil
// before First, Last, Seek, or Next succeeds or after scanning ends.
func (c *Cursor) Value() (value []byte) {
	if c.keyView == nil && c.valueView == nil {
		return nil
	}
	if !c.copied {
		c.materialize()
	}

	return c.value
}

// UnmarshalValue decodes the current entry's value directly from ValueView into
// dst without copying the raw value slice. It returns ErrNilValue if dst is
// nil, the cursor's error if one occurred, or ErrNotFound if the cursor is not
// positioned on a valid entry.
func (c *Cursor) UnmarshalValue(dst enkodo.Decodee) (err error) {
	if dst == nil {
		return ErrNilValue
	}
	if c == nil {
		return ErrNotFound
	}
	if c.err != nil {
		return c.err
	}
	if c.keyView == nil && c.valueView == nil {
		return ErrNotFound
	}

	return enkodo.Unmarshal(c.valueView, dst)
}

// Err reports an error encountered while scanning.
func (c *Cursor) Err() (err error) {
	return c.err
}

// Close releases the snapshot early. It is safe to call more than once.
func (c *Cursor) Close() (err error) {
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
	c.prefix, c.start, c.end = nil, nil, nil
	c.overlay, c.overlayIdx = nil, 0
	c.baseEntry = tree.Entry{}
	c.baseValid, c.baseDone = false, false
	c.dir = iterDirNone
	c.exhausted = false
	c.key, c.value, c.scratch = nil, nil, nil
	c.resetEntry()
	return err
}

func (c *Cursor) resetEntry() {
	c.keyView, c.valueView = nil, nil
	c.key, c.value = nil, nil
	c.copied = false
}

func (c *Cursor) materialize() {
	var (
		klen = len(c.keyView)
		vlen = len(c.valueView)
	)

	c.copied = true
	if klen == 0 && vlen == 0 {
		c.key, c.value = []byte{}, []byte{}
		return
	}

	var buf = make([]byte, klen+vlen)
	copy(buf, c.keyView)
	copy(buf[klen:], c.valueView)
	switch {
	case klen == 0:
		c.key, c.value = []byte{}, buf
	case vlen == 0:
		c.key, c.value = buf, []byte{}
	default:
		c.key, c.value = buf[:klen:klen], buf[klen:klen+vlen:klen+vlen]
	}
}

func (c *Cursor) stop(err error) (key, value []byte) {
	if err == nil && c.tx != nil {
		c.exhausted = true
		c.dir = iterDirNone
		c.baseValid, c.baseDone = false, false
		c.resetEntry()
		return nil, nil
	}

	c.err = errors.Join(err, c.Close())
	return nil, nil
}
