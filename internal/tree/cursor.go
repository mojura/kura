package tree

import "github.com/mojura/kura/internal/disk"

type cursorFrame struct {
	node   Node
	offset uint64
	next   int
}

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
	clear(c.stack)
	c.stack = c.stack[:0]
	c.leaf = Node{}
	c.next = 0
	c.cellEnd = 0
	return c.descend(root, key)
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

		if c.stack == nil {
			c.stack = make([]cursorFrame, 0, 3)
		}
		c.stack = append(c.stack, cursorFrame{node: n, offset: offset, next: i + 1})
		if offset, err = n.Child(i, offset); err != nil {
			return err
		}
	}

	return nil
}

func (c *Cursor) nextLeaf() (moved bool, err error) {
	for len(c.stack) > 0 {
		var (
			stack = c.stack
			last  = len(stack) - 1
			frame = &stack[last]
		)

		if frame.next == frame.node.count {
			*frame = cursorFrame{}
			c.stack = stack[:last]
			continue
		}

		var child uint64
		if child, err = frame.node.Child(frame.next, frame.offset); err != nil {
			return false, err
		}

		frame.next++
		return true, c.descend(child, nil)
	}

	return false, nil
}
