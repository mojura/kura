package kura

import (
	"bytes"
	"errors"

	"github.com/mojura/kura/internal/tree"
)

func newIterator(s *snapshot, start, end []byte, verifyChecksum bool) (it *Iterator, err error) {
	it = &Iterator{generation: s.generation, end: bytes.Clone(end), verifyChecksum: verifyChecksum}
	if end != nil && bytes.Compare(start, end) >= 0 {
		return it, it.Close()
	}

	if it.cursor, err = tree.MakeCursor(s.generation.read, s.root, start); err != nil {
		return nil, errors.Join(err, it.Close())
	}

	return it, nil
}

// Iterator scans an immutable root in ascending byte order. It releases its
// snapshot on exhaustion, on an error, or when closed. Use it in one goroutine.
type Iterator struct {
	generation     *generation
	cursor         tree.Cursor
	end            []byte
	key            []byte
	value          []byte
	err            error
	verifyChecksum bool
}

// Next advances to the next entry. Check Err after it returns false.
func (it *Iterator) Next() (ok bool) {
	it.key, it.value = nil, nil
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

	if it.value, err = it.generation.readValue(entry, it.verifyChecksum); err != nil {
		return it.stop(err)
	}
	// Allocate the exact key length to avoid append's capacity rounding.
	it.key = make([]byte, len(entry.Key))
	copy(it.key, entry.Key)
	return true
}

// Key returns a caller-owned copy of the key at the current entry.
func (it *Iterator) Key() (key []byte) {
	return it.key
}

// Value returns a caller-owned copy of the value at the current entry.
func (it *Iterator) Value() (value []byte) {
	return it.value
}

// Err reports an error encountered while scanning.
func (it *Iterator) Err() (err error) {
	return it.err
}

// Close releases the snapshot early. It is safe to call more than once.
func (it *Iterator) Close() (err error) {
	if it.generation == nil {
		return nil
	}

	err = it.generation.release()
	it.generation = nil
	it.cursor = tree.Cursor{}
	it.end, it.key, it.value = nil, nil, nil
	return err
}

func (it *Iterator) stop(err error) (ok bool) {
	it.err = errors.Join(err, it.Close())
	return false
}
