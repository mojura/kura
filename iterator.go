package kura

import (
	"bytes"
	"errors"

	"github.com/mojura/enkodo"
	"github.com/mojura/kura/internal/tree"
)

func newIterator(s *snapshot, shard uint32, start, end, prefix []byte, verifyChecksum bool) (out *Iterator, err error) {
	var it Iterator
	it.generation = s.generation
	it.epoch = s.epoch
	it.epochTag = s.epochTag
	it.shard = shard
	it.root = s.root
	it.prefix = prefix
	it.start = bytes.Clone(start)
	it.end = bytes.Clone(end)
	it.verifyChecksum = verifyChecksum
	if end != nil && bytes.Compare(start, end) >= 0 {
		return &it, it.Close()
	}

	if it.cursor, err = tree.MakeCursor(s.generation.read, s.root, start); err != nil {
		return nil, errors.Join(err, it.Close())
	}

	return &it, nil
}

func newTxIterator(tx *Tx, start, end, prefix []byte, overlay []txOverlayEntry, verifyChecksum bool) (out *Iterator, err error) {
	var it Iterator
	it.generation = tx.view.generation
	it.root = tx.view.root
	it.tx = tx
	it.prefix = prefix
	it.start = bytes.Clone(start)
	it.end = bytes.Clone(end)
	it.overlay = overlay
	it.verifyChecksum = verifyChecksum
	if end != nil && bytes.Compare(start, end) >= 0 {
		return &it, it.Close()
	}

	if it.cursor, err = tree.MakeCursor(tx.view.generation.read, tx.view.root, start); err != nil {
		return nil, errors.Join(err, it.Close())
	}

	return &it, nil
}

// Iterator scans an immutable snapshot in ascending or descending byte order.
// It releases its snapshot on exhaustion, on an error, or when closed. Use it
// in one goroutine.
type Iterator struct {
	generation     *generation
	epoch          *readEpoch
	epochTag       uint64
	shard          uint32
	root           uint64
	tx             *Tx
	cursor         tree.Cursor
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
}

// Seek positions the iterator at the first entry with key >= target within the
// iterator's bounds and returns whether an entry is available. Check Err after
// it returns false.
func (it *Iterator) Seek(key []byte) (ok bool) {
	it.resetEntry()
	if it.tx != nil && it.tx.closed {
		return it.stop(ErrTxClosed)
	}
	if it.generation == nil || it.err != nil {
		return false
	}

	var (
		stackBuf [bucketKeyStackSize]byte
		target   = key
	)

	if len(it.prefix) > 0 {
		target = joinPrefix(&stackBuf, it.prefix, key)
	}
	if bytes.Compare(target, it.start) < 0 {
		target = it.start
	}
	if it.end != nil && bytes.Compare(target, it.end) >= 0 {
		return it.stop(nil)
	}

	var err error
	if err = it.cursor.Seek(it.root, target); err != nil {
		return it.stop(err)
	}
	if len(it.overlay) > 0 {
		it.baseValid = false
		it.baseDone = false
		it.overlayIdx = findOverlayIndex(it.overlay, target)
	}

	it.dir = iterDirNone
	return it.Next()
}

// Last positions the iterator at the last entry within the iterator's bounds
// and returns whether an entry is available. Check Err after it returns false.
func (it *Iterator) Last() (ok bool) {
	it.resetEntry()
	if it.tx != nil && it.tx.closed {
		return it.stop(ErrTxClosed)
	}
	if it.generation == nil || it.err != nil {
		return false
	}

	var err error
	switch it.end != nil {
	case true:
		err = it.cursor.Seek(it.root, it.end)
	default:
		err = it.cursor.SeekLast(it.root)
	}
	if err != nil {
		return it.stop(err)
	}

	if len(it.overlay) > 0 {
		it.baseValid = false
		it.baseDone = false
		it.overlayIdx = len(it.overlay)
	}

	it.dir = iterDirBackward
	if len(it.overlay) > 0 {
		return it.prevMerged()
	}

	return it.prevDirect()
}

// Next advances to the next entry. Check Err after it returns false.
func (it *Iterator) Next() (ok bool) {
	if it.tx != nil && it.tx.closed {
		it.resetEntry()
		return it.stop(ErrTxClosed)
	}
	if it.generation == nil || it.err != nil {
		it.resetEntry()
		return false
	}

	var prevKey = it.keyView
	it.resetEntry()
	if it.dir == iterDirBackward {
		if err := it.reverseToForward(prevKey); err != nil {
			return it.stop(err)
		}
	}

	it.dir = iterDirForward
	if len(it.overlay) > 0 {
		return it.nextMerged()
	}

	return it.nextDirect()
}

// Prev moves to the previous entry within the iterator's bounds. Check Err
// after it returns false.
func (it *Iterator) Prev() (ok bool) {
	if it.tx != nil && it.tx.closed {
		it.resetEntry()
		return it.stop(ErrTxClosed)
	}
	if it.generation == nil || it.err != nil {
		it.resetEntry()
		return false
	}

	var prevKey = it.keyView
	it.resetEntry()
	switch it.dir {
	case iterDirNone:
		return it.stop(nil)
	case iterDirForward:
		if err := it.reverseToBackward(prevKey); err != nil {
			return it.stop(err)
		}
	}

	it.dir = iterDirBackward
	if len(it.overlay) > 0 {
		return it.prevMerged()
	}

	return it.prevDirect()
}

func (it *Iterator) nextDirect() (ok bool) {
	var entry, found, err = it.cursor.Next()
	if err != nil || !found {
		return it.stop(err)
	}
	if it.end != nil && bytes.Compare(entry.Key, it.end) >= 0 {
		return it.stop(nil)
	}

	return it.setBaseEntry(entry)
}

func (it *Iterator) prevDirect() (ok bool) {
	var entry, found, err = it.cursor.Prev()
	if err != nil || !found {
		return it.stop(err)
	}
	if bytes.Compare(entry.Key, it.start) < 0 {
		return it.stop(nil)
	}

	return it.setBaseEntry(entry)
}

func (it *Iterator) nextMerged() (ok bool) {
	for {
		var err error
		if err = it.loadBase(); err != nil {
			return it.stop(err)
		}

		var (
			hasOverlay = it.overlayIdx < len(it.overlay)
			hasBase    = it.baseValid
		)

		switch {
		case !hasBase && !hasOverlay:
			return it.stop(nil)

		case hasBase && (!hasOverlay || bytes.Compare(it.baseEntry.Key, it.overlay[it.overlayIdx].key) < 0):
			var entry = it.baseEntry
			it.baseValid = false
			return it.setBaseEntry(entry)

		default:
			var ov = it.overlay[it.overlayIdx]
			it.overlayIdx++
			if hasBase && bytes.Equal(it.baseEntry.Key, ov.key) {
				it.baseValid = false
			}
			if ov.remove {
				continue
			}

			return it.setOverlayEntry(ov)
		}
	}
}

func (it *Iterator) prevMerged() (ok bool) {
	for {
		var err error
		if err = it.loadBasePrev(); err != nil {
			return it.stop(err)
		}

		var (
			hasOverlay = it.overlayIdx > 0
			hasBase    = it.baseValid
		)

		switch {
		case !hasBase && !hasOverlay:
			return it.stop(nil)

		case hasBase && (!hasOverlay || bytes.Compare(it.baseEntry.Key, it.overlay[it.overlayIdx-1].key) > 0):
			var entry = it.baseEntry
			it.baseValid = false
			return it.setBaseEntry(entry)

		default:
			it.overlayIdx--
			var ov = it.overlay[it.overlayIdx]
			if hasBase && bytes.Equal(it.baseEntry.Key, ov.key) {
				it.baseValid = false
			}
			if ov.remove {
				continue
			}

			return it.setOverlayEntry(ov)
		}
	}
}

func (it *Iterator) reverseToForward(prevKey []byte) (err error) {
	if len(it.overlay) == 0 {
		_, _, err = it.cursor.Next()
		return err
	}

	it.baseValid = false
	it.baseDone = false
	for it.overlayIdx < len(it.overlay) && comparePrefixed(it.overlay[it.overlayIdx].key, it.prefix, prevKey) <= 0 {
		it.overlayIdx++
	}

	for {
		var (
			entry tree.Entry
			found bool
		)

		if entry, found, err = it.cursor.Next(); err != nil {
			return err
		}
		if !found || (it.end != nil && bytes.Compare(entry.Key, it.end) >= 0) {
			it.baseDone = true
			return nil
		}
		if comparePrefixed(entry.Key, it.prefix, prevKey) > 0 {
			it.baseEntry = entry
			it.baseValid = true
			return nil
		}
	}
}

func (it *Iterator) reverseToBackward(prevKey []byte) (err error) {
	if len(it.overlay) == 0 {
		_, _, err = it.cursor.Prev()
		return err
	}

	it.baseValid = false
	it.baseDone = false
	for it.overlayIdx > 0 && comparePrefixed(it.overlay[it.overlayIdx-1].key, it.prefix, prevKey) >= 0 {
		it.overlayIdx--
	}

	for {
		var (
			entry tree.Entry
			found bool
		)

		if entry, found, err = it.cursor.Prev(); err != nil {
			return err
		}
		if !found || bytes.Compare(entry.Key, it.start) < 0 {
			it.baseDone = true
			return nil
		}
		if comparePrefixed(entry.Key, it.prefix, prevKey) < 0 {
			it.baseEntry = entry
			it.baseValid = true
			return nil
		}
	}
}

func (it *Iterator) setBaseEntry(entry tree.Entry) (ok bool) {
	var err error
	if it.keyView, it.valueView, err = it.generation.readEntryView(entry, &it.scratch, it.verifyChecksum); err != nil {
		return it.stop(err)
	}
	if len(it.prefix) > 0 {
		it.keyView = it.keyView[len(it.prefix):]
	}

	return true
}

func (it *Iterator) setOverlayEntry(ov txOverlayEntry) (ok bool) {
	it.keyView = ov.key
	if len(it.prefix) > 0 {
		it.keyView = it.keyView[len(it.prefix):]
	}

	it.valueView = ov.value
	return true
}

func (it *Iterator) loadBase() (err error) {
	if it.baseValid || it.baseDone {
		return nil
	}

	var (
		entry tree.Entry
		found bool
	)

	if entry, found, err = it.cursor.Next(); err != nil {
		return err
	}
	if !found || (it.end != nil && bytes.Compare(entry.Key, it.end) >= 0) {
		it.baseDone = true
		return nil
	}

	it.baseEntry = entry
	it.baseValid = true
	return nil
}

func (it *Iterator) loadBasePrev() (err error) {
	if it.baseValid || it.baseDone {
		return nil
	}

	var (
		entry tree.Entry
		found bool
	)

	if entry, found, err = it.cursor.Prev(); err != nil {
		return err
	}
	if !found || bytes.Compare(entry.Key, it.start) < 0 {
		it.baseDone = true
		return nil
	}

	it.baseEntry = entry
	it.baseValid = true
	return nil
}

// KeyView returns a read-only view of the key at the current entry. The slice
// is valid until the next call to Next, Prev, Seek, Last, or Close and must not
// be modified.
func (it *Iterator) KeyView() (key []byte) {
	return it.keyView
}

// ValueView returns a read-only view of the value at the current entry. The
// slice is valid until the next call to Next, Prev, Seek, Last, or Close and
// must not be modified.
func (it *Iterator) ValueView() (value []byte) {
	return it.valueView
}

// Key returns a caller-owned copy of the key at the current entry, or nil
// before Next, Seek, or Last succeeds or after iteration ends.
func (it *Iterator) Key() (key []byte) {
	if it.keyView == nil && it.valueView == nil {
		return nil
	}
	if !it.copied {
		it.materialize()
	}

	return it.key
}

// Value returns a caller-owned copy of the value at the current entry, or nil
// before Next, Seek, or Last succeeds or after iteration ends.
func (it *Iterator) Value() (value []byte) {
	if it.keyView == nil && it.valueView == nil {
		return nil
	}
	if !it.copied {
		it.materialize()
	}

	return it.value
}

// UnmarshalValue decodes the current entry's value directly from ValueView into
// dst without copying the raw value slice. It returns ErrNilValue if dst is
// nil, the iterator's error if one occurred, or ErrNotFound if the iterator is
// not positioned on a valid entry.
func (it *Iterator) UnmarshalValue(dst enkodo.Decodee) (err error) {
	if dst == nil {
		return ErrNilValue
	}
	if it == nil {
		return ErrNotFound
	}
	if it.err != nil {
		return it.err
	}
	if it.keyView == nil && it.valueView == nil {
		return ErrNotFound
	}

	return enkodo.Unmarshal(it.valueView, dst)
}

// Err reports an error encountered while scanning.
func (it *Iterator) Err() (err error) {
	return it.err
}

// Close releases the snapshot early. It is safe to call more than once.
func (it *Iterator) Close() (err error) {
	if it.epoch != nil {
		err = it.epoch.release(it.shard, it.epochTag)
	}

	it.generation = nil
	it.epoch = nil
	it.epochTag = 0
	it.shard = 0
	it.root = 0
	it.tx = nil
	it.cursor = tree.Cursor{}
	it.prefix, it.start, it.end = nil, nil, nil
	it.overlay, it.overlayIdx = nil, 0
	it.baseEntry = tree.Entry{}
	it.baseValid, it.baseDone = false, false
	it.dir = iterDirNone
	it.key, it.value, it.scratch = nil, nil, nil
	it.resetEntry()
	return err
}

func (it *Iterator) resetEntry() {
	it.keyView, it.valueView = nil, nil
	it.key, it.value = nil, nil
	it.copied = false
}

func (it *Iterator) materialize() {
	var (
		klen = len(it.keyView)
		vlen = len(it.valueView)
	)

	it.copied = true
	if klen == 0 && vlen == 0 {
		it.key, it.value = []byte{}, []byte{}
		return
	}

	var buf = make([]byte, klen+vlen)
	copy(buf, it.keyView)
	copy(buf[klen:], it.valueView)
	switch {
	case klen == 0:
		it.key, it.value = []byte{}, buf
	case vlen == 0:
		it.key, it.value = buf, []byte{}
	default:
		it.key, it.value = buf[:klen:klen], buf[klen:klen+vlen:klen+vlen]
	}
}

func (it *Iterator) stop(err error) (ok bool) {
	it.err = errors.Join(err, it.Close())
	return false
}
