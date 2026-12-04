package kura

import (
	"bytes"
	"errors"

	"github.com/mojura/enkodo"
	"github.com/mojura/kura/internal/tree"
)

func newIterator(s *snapshot, shard uint32, start, end, prefix []byte, verifyChecksum bool) (it *Iterator, err error) {
	it = &Iterator{
		generation:     s.generation,
		epoch:          s.epoch,
		epochTag:       s.epochTag,
		shard:          shard,
		root:           s.root,
		prefix:         prefix,
		end:            bytes.Clone(end),
		verifyChecksum: verifyChecksum,
	}
	if end != nil && bytes.Compare(start, end) >= 0 {
		return it, it.Close()
	}

	if it.cursor, err = tree.MakeCursor(s.generation.read, s.root, start); err != nil {
		return nil, errors.Join(err, it.Close())
	}

	return it, nil
}

// Iterator scans an immutable snapshot in ascending byte order. It releases
// its snapshot on exhaustion, on an error, or when closed. Use it in one
// goroutine.
type Iterator struct {
	generation     *generation
	epoch          *readEpoch
	epochTag       uint64
	shard          uint32
	root           uint64
	cursor         tree.Cursor
	prefix         []byte
	end            []byte
	keyView        []byte
	valueView      []byte
	key            []byte
	value          []byte
	scratch        []byte
	err            error
	verifyChecksum bool
	copied         bool
}

// Seek positions the iterator at the first entry with key >= target and
// returns whether an entry is available. Check Err after it returns false.
func (it *Iterator) Seek(key []byte) (ok bool) {
	it.keyView, it.valueView = nil, nil
	it.key, it.value = nil, nil
	it.copied = false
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
	if it.end != nil && bytes.Compare(target, it.end) >= 0 {
		return it.stop(nil)
	}

	var err error
	if err = it.cursor.Seek(it.root, target); err != nil {
		return it.stop(err)
	}

	return it.Next()
}

// Next advances to the next entry. Check Err after it returns false.
func (it *Iterator) Next() (ok bool) {
	it.keyView, it.valueView = nil, nil
	it.key, it.value = nil, nil
	it.copied = false
	if it.generation == nil {
		return false
	}

	var entry, found, err = it.cursor.Next()
	if err != nil || !found {
		return it.stop(err)
	}
	if it.end != nil && bytes.Compare(entry.Key, it.end) >= 0 {
		return it.stop(nil)
	}

	if it.keyView, it.valueView, err = it.generation.readEntryView(entry, &it.scratch, it.verifyChecksum); err != nil {
		return it.stop(err)
	}
	if len(it.prefix) > 0 {
		it.keyView = it.keyView[len(it.prefix):]
	}

	return true
}

// KeyView returns a read-only view of the key at the current entry. The slice
// is valid until the next call to Next, Seek, or Close and must not be modified.
func (it *Iterator) KeyView() (key []byte) {
	return it.keyView
}

// ValueView returns a read-only view of the value at the current entry. The
// slice is valid until the next call to Next, Seek, or Close and must not be modified.
func (it *Iterator) ValueView() (value []byte) {
	return it.valueView
}

// Key returns a caller-owned copy of the key at the current entry, or nil
// before Next or Seek succeeds or after iteration ends.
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
// before Next or Seek succeeds or after iteration ends.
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
	if it.epoch == nil {
		return nil
	}

	err = it.epoch.release(it.shard, it.epochTag)
	it.generation = nil
	it.epoch = nil
	it.epochTag = 0
	it.shard = 0
	it.root = 0
	it.cursor = tree.Cursor{}
	it.prefix, it.end, it.keyView, it.valueView = nil, nil, nil, nil
	it.key, it.value, it.scratch = nil, nil, nil
	it.copied = false
	return err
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
