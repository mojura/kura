package kura

import (
	"bytes"
	"errors"
)

type iteratorFrame struct {
	node   node
	offset uint64
	next   int
}

func newIterator(s *snapshot, start, end []byte) (it *Iterator, err error) {
	it = &Iterator{generation: s.generation, end: bytes.Clone(end)}
	if end != nil && bytes.Compare(start, end) >= 0 {
		return it, it.Close()
	}

	if err = it.descend(s.root, start); err != nil {
		return nil, errors.Join(err, it.Close())
	}

	return it, nil
}

// Iterator scans an immutable root in ascending byte order. It releases its
// snapshot on exhaustion, on an error, or when closed. Use it in one goroutine.
type Iterator struct {
	generation *generation
	stack      []iteratorFrame
	leaf       node
	next       int
	end        []byte
	key        []byte
	value      []byte
	err        error
}

// Next advances to the next entry. Check Err after it returns false.
func (it *Iterator) Next() (ok bool) {
	it.key, it.value = nil, nil
	if it.generation == nil {
		return false
	}

	for it.next == it.leaf.count {
		if moved, err := it.nextLeaf(); !moved || err != nil {
			return it.stop(err)
		}
	}

	c, err := it.leaf.cell(it.next)
	if err != nil {
		return it.stop(err)
	}
	if it.end != nil && bytes.Compare(c.key, it.end) >= 0 {
		return it.stop(nil)
	}

	if it.value, err = it.generation.readValue(c); err != nil {
		return it.stop(err)
	}
	it.key = bytes.Clone(c.key)
	it.next++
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
	it.stack = nil
	it.leaf = node{}
	it.end, it.key, it.value = nil, nil, nil
	return err
}

func (it *Iterator) stop(err error) (ok bool) {
	it.err = errors.Join(err, it.Close())
	return false
}

func (it *Iterator) descend(offset uint64, start []byte) (err error) {
	for offset != 0 {
		n, err := it.generation.readNode(offset)
		if err != nil {
			return err
		}

		if n.kind == nodeLeaf {
			it.leaf, it.next = n, 0
			if start != nil {
				it.next, _, err = n.search(start)
			}
			return err
		}

		var i int
		if start != nil {
			if i, err = n.childIndex(start); err != nil {
				return err
			}
		}
		it.stack = append(it.stack, iteratorFrame{node: n, offset: offset, next: i + 1})
		if offset, err = n.child(i, offset); err != nil {
			return err
		}
	}

	return nil
}

func (it *Iterator) nextLeaf() (moved bool, err error) {
	for len(it.stack) > 0 {
		var last = len(it.stack) - 1
		f := &it.stack[last]
		if f.next == f.node.count {
			*f = iteratorFrame{}
			it.stack = it.stack[:last]
			continue
		}

		child, err := f.node.child(f.next, f.offset)
		if err != nil {
			return false, err
		}
		f.next++
		return true, it.descend(child, nil)
	}

	return false, nil
}
