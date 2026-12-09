package tree

import "github.com/mojura/kura/internal/disk"

// MakeIterator seeks to the first entry at or above start in the given root.
func MakeIterator(read Reader, root uint64, start []byte) (it Iterator, err error) {
	it.read = read
	if err = it.Seek(root, start); err != nil {
		return Iterator{}, err
	}

	return it, nil
}

// Iterator walks an immutable tree in key order using a stack of branch pages.
type Iterator struct {
	read    Reader
	stack   []iteratorFrame
	leaf    Node
	next    int32
	cellEnd int32
}

// Seek repositions the iterator at the first entry at or above key in root,
// reusing any existing branch stack capacity.
func (it *Iterator) Seek(root uint64, key []byte) (err error) {
	it.reset()
	return it.descend(root, key)
}

// SeekLast repositions the iterator after the last entry in root, reusing any
// existing branch stack capacity.
func (it *Iterator) SeekLast(root uint64) (err error) {
	it.reset()
	return it.descendLast(root)
}

// Next returns the next entry, or reports exhaustion.
func (it *Iterator) Next() (entry Entry, found bool, err error) {
	for int(it.next) == it.leaf.count {
		if found, err = it.nextLeaf(); err != nil || !found {
			return entry, false, err
		}
	}

	var start int
	if entry, start, err = it.leaf.entryWithEnd(int(it.next), int(it.cellEnd)); err != nil {
		return entry, false, err
	}

	it.next++
	it.cellEnd = int32(start)
	return entry, true, nil
}

// Prev returns the previous entry, or reports exhaustion.
func (it *Iterator) Prev() (entry Entry, found bool, err error) {
	for it.next == 0 {
		if found, err = it.prevLeaf(); err != nil || !found {
			return entry, false, err
		}
	}

	var (
		idx = int(it.next) - 1
		end = disk.PageSize
	)

	if idx > 0 {
		end = it.leaf.cellOffset(idx - 1)
	}
	if entry, _, err = it.leaf.entryWithEnd(idx, end); err != nil {
		return entry, false, err
	}

	it.next = int32(idx)
	it.cellEnd = int32(end)
	return entry, true, nil
}

func (it *Iterator) reset() {
	clear(it.stack)
	it.stack = it.stack[:0]
	it.leaf = Node{}
	it.next = 0
	it.cellEnd = 0
}

func (it *Iterator) descend(offset uint64, start []byte) (err error) {
	for offset != 0 {
		if len(it.stack) >= maxTreeDepth {
			return errInvalidNode
		}

		var n Node
		if n, err = it.read.ReadNode(offset); err != nil {
			return err
		}

		if n.kind == nodeLeaf {
			it.leaf, it.next, it.cellEnd = n, 0, disk.PageSize
			if start != nil {
				var idx int
				if idx, _, err = n.search(start); err != nil {
					return err
				}

				it.next = int32(idx)
				if idx > 0 && idx < n.count {
					it.cellEnd = int32(n.cellOffset(idx - 1))
				}
			}

			return nil
		}

		var i int
		if start != nil {
			if i, err = n.childIndex(start); err != nil {
				return err
			}
		}

		if offset, err = it.pushFrame(n, offset, i); err != nil {
			return err
		}
	}

	return nil
}

func (it *Iterator) descendLast(offset uint64) (err error) {
	for offset != 0 {
		if len(it.stack) >= maxTreeDepth {
			return errInvalidNode
		}

		var n Node
		if n, err = it.read.ReadNode(offset); err != nil {
			return err
		}

		if n.kind == nodeLeaf {
			it.leaf, it.next, it.cellEnd = n, int32(n.count), disk.PageSize
			if n.count > 0 {
				it.cellEnd = int32(n.free)
			}

			return nil
		}

		if offset, err = it.pushFrame(n, offset, n.count-1); err != nil {
			return err
		}
	}

	return nil
}

func (it *Iterator) pushFrame(n Node, offset uint64, child int) (nextOffset uint64, err error) {
	if nextOffset, err = n.Child(child, offset); err != nil {
		return 0, err
	}
	if it.stack == nil {
		it.stack = make([]iteratorFrame, 0, 3)
	}

	it.stack = append(it.stack, iteratorFrame{node: n, offset: offset, next: child + 1})
	return nextOffset, nil
}

func (it *Iterator) nextLeaf() (moved bool, err error) {
	for i := len(it.stack) - 1; i >= 0; i-- {
		var frame = &it.stack[i]
		if frame.next == frame.node.count {
			continue
		}

		var child uint64
		if child, err = frame.node.Child(frame.next, frame.offset); err != nil {
			return false, err
		}

		clear(it.stack[i+1:])
		it.stack = it.stack[:i+1]
		frame.next++
		return true, it.descend(child, nil)
	}

	return false, nil
}

func (it *Iterator) prevLeaf() (moved bool, err error) {
	for i := len(it.stack) - 1; i >= 0; i-- {
		var frame = &it.stack[i]
		if frame.next <= 1 {
			continue
		}

		var child uint64
		if child, err = frame.node.Child(frame.next-2, frame.offset); err != nil {
			return false, err
		}

		clear(it.stack[i+1:])
		it.stack = it.stack[:i+1]
		frame.next--
		return true, it.descendLast(child)
	}

	return false, nil
}
