package tree

import "github.com/mojura/kura/internal/disk"

// MakeCursor seeks to the first entry at or above start in the given root.
func MakeCursor(read Reader, root uint64, start []byte) (c Cursor, err error) {
	c.read = read
	if err = c.Seek(root, start); err != nil {
		return Cursor{}, err
	}

	return c, nil
}

// Cursor walks an immutable tree in key order using a stack of branch pages.
type Cursor struct {
	read    Reader
	stack   []cursorFrame
	leaf    Node
	next    int32
	cellEnd int32
}

// Seek repositions the cursor at the first entry at or above key in root,
// reusing any existing branch stack capacity.
func (c *Cursor) Seek(root uint64, key []byte) (err error) {
	c.reset()
	return c.descend(root, key)
}

// SeekLast repositions the cursor after the last entry in root, reusing any
// existing branch stack capacity.
func (c *Cursor) SeekLast(root uint64) (err error) {
	c.reset()
	return c.descendLast(root)
}

// Next returns the next entry, or reports exhaustion.
func (c *Cursor) Next() (entry Entry, found bool, err error) {
	for int(c.next) == c.leaf.count {
		if found, err = c.nextLeaf(); err != nil || !found {
			return entry, false, err
		}
	}

	var start int
	if entry, start, err = c.leaf.entryWithEnd(int(c.next), int(c.cellEnd)); err != nil {
		return entry, false, err
	}

	c.next++
	c.cellEnd = int32(start)
	return entry, true, nil
}

// Prev returns the previous entry, or reports exhaustion.
func (c *Cursor) Prev() (entry Entry, found bool, err error) {
	for c.next == 0 {
		if found, err = c.prevLeaf(); err != nil || !found {
			return entry, false, err
		}
	}

	var (
		idx = int(c.next) - 1
		end = disk.PageSize
	)

	if idx > 0 {
		end = c.leaf.cellOffset(idx - 1)
	}
	if entry, _, err = c.leaf.entryWithEnd(idx, end); err != nil {
		return entry, false, err
	}

	c.next = int32(idx)
	c.cellEnd = int32(end)
	return entry, true, nil
}

func (c *Cursor) reset() {
	clear(c.stack)
	c.stack = c.stack[:0]
	c.leaf = Node{}
	c.next = 0
	c.cellEnd = 0
}

func (c *Cursor) descend(offset uint64, start []byte) (err error) {
	for offset != 0 {
		if len(c.stack) >= maxTreeDepth {
			return errInvalidNode
		}

		var n Node
		if n, err = c.read.ReadNode(offset); err != nil {
			return err
		}

		if n.kind == nodeLeaf {
			c.leaf, c.next, c.cellEnd = n, 0, disk.PageSize
			if start != nil {
				var idx int
				if idx, _, err = n.search(start); err != nil {
					return err
				}

				c.next = int32(idx)
				if idx > 0 && idx < n.count {
					c.cellEnd = int32(n.cellOffset(idx - 1))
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

		if offset, err = c.pushFrame(n, offset, i); err != nil {
			return err
		}
	}

	return nil
}

func (c *Cursor) descendLast(offset uint64) (err error) {
	for offset != 0 {
		if len(c.stack) >= maxTreeDepth {
			return errInvalidNode
		}

		var n Node
		if n, err = c.read.ReadNode(offset); err != nil {
			return err
		}

		if n.kind == nodeLeaf {
			c.leaf, c.next, c.cellEnd = n, int32(n.count), disk.PageSize
			if n.count > 0 {
				c.cellEnd = int32(n.free)
			}

			return nil
		}

		if offset, err = c.pushFrame(n, offset, n.count-1); err != nil {
			return err
		}
	}

	return nil
}

func (c *Cursor) pushFrame(n Node, offset uint64, child int) (nextOffset uint64, err error) {
	if nextOffset, err = n.Child(child, offset); err != nil {
		return 0, err
	}
	if c.stack == nil {
		c.stack = make([]cursorFrame, 0, 3)
	}

	c.stack = append(c.stack, cursorFrame{node: n, offset: offset, next: child + 1})
	return nextOffset, nil
}

func (c *Cursor) nextLeaf() (moved bool, err error) {
	for i := len(c.stack) - 1; i >= 0; i-- {
		var frame = &c.stack[i]
		if frame.next == frame.node.count {
			continue
		}

		var child uint64
		if child, err = frame.node.Child(frame.next, frame.offset); err != nil {
			return false, err
		}

		clear(c.stack[i+1:])
		c.stack = c.stack[:i+1]
		frame.next++
		return true, c.descend(child, nil)
	}

	return false, nil
}

func (c *Cursor) prevLeaf() (moved bool, err error) {
	for i := len(c.stack) - 1; i >= 0; i-- {
		var frame = &c.stack[i]
		if frame.next <= 1 {
			continue
		}

		var child uint64
		if child, err = frame.node.Child(frame.next-2, frame.offset); err != nil {
			return false, err
		}

		clear(c.stack[i+1:])
		c.stack = c.stack[:i+1]
		frame.next--
		return true, c.descendLast(child)
	}

	return false, nil
}
