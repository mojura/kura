package tree

import (
	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/valuelog"
)

const compactPageBuffer = 64 * disk.PageSize

// MakeBuilder starts a sorted rebuild and streams packed pages to write.
func MakeBuilder(write func(uint64, []byte) error) (b Builder) {
	b.write = write
	b.end = disk.DataStart
	b.pages = make([]byte, 0, compactPageBuffer)
	return b
}

// Builder writes packed leaves and then branch levels in offset order.
// It retains each level's child references while streaming its pages to disk.
type Builder struct {
	write     func(uint64, []byte) error
	children  []cell
	end       uint64
	pages     []byte
	leaf      []cell
	leafBytes int
}

// Add packs the next record in sorted order. Its slices must remain valid
// through Finish.
func (b *Builder) Add(key, value []byte, ref valuelog.Ref) (err error) {
	var c = cell{key: key, value: value, ref: ref}
	if !c.valid(nodeLeaf) {
		return errInvalidNode
	}
	var size = c.size(nodeLeaf)
	if b.leafBytes+size > nodeCapacity {
		if err = b.flushLeaf(); err != nil {
			return err
		}
	}

	b.leaf = append(b.leaf, c)
	b.leafBytes += size
	return nil
}

// Finish flushes the final leaf and branch levels, returning the root and end.
func (b *Builder) Finish() (root, end uint64, err error) {
	if len(b.leaf) != 0 {
		if err = b.flushLeaf(); err != nil {
			return 0, 0, err
		}
	}

	var level = b.children
	b.children = nil
	for len(level) > 1 {
		if level, err = b.writeBranches(level); err != nil {
			return 0, 0, err
		}
	}

	if len(level) == 1 {
		root = level[0].child
	}
	if err = b.flushPages(); err != nil {
		return 0, 0, err
	}

	return root, b.end, nil
}

func (b *Builder) flushLeaf() (err error) {
	var child cell
	if child, err = b.writeNode(nodeLeaf, b.leaf, b.leaf[0].key); err != nil {
		return err
	}

	b.children = append(b.children, child)
	clear(b.leaf)
	b.leaf, b.leafBytes = b.leaf[:0], 0
	return nil
}

func (b *Builder) writeBranches(level []cell) (parents []cell, err error) {
	for len(level) > 0 {
		var fence = level[0].key
		level[0].key = nil
		var used = level[0].size(nodeBranch)
		var n = 1
		for n < len(level) {
			var size = level[n].size(nodeBranch)
			if used+size > nodeCapacity {
				break
			}
			used += size
			n++
		}

		var parent cell
		if parent, err = b.writeNode(nodeBranch, level[:n], fence); err != nil {
			return nil, err
		}
		parents = append(parents, parent)
		level = level[n:]
	}

	return parents, nil
}

func (b *Builder) writeNode(kind nodeType, cells []cell, fence []byte) (child cell, err error) {
	if len(b.pages) == cap(b.pages) {
		if err = b.flushPages(); err != nil {
			return child, err
		}
	}

	var start = len(b.pages)
	var offset = b.end + uint64(start)
	if !disk.ValidOffset(offset) {
		return child, disk.ErrInvalidCommit
	}

	b.pages = b.pages[:start+disk.PageSize]
	if err = packNode((*disk.Page)(b.pages[start:]), kind, cells); err != nil {
		return child, err
	}

	return cell{key: fence, child: offset}, nil
}

func (b *Builder) flushPages() (err error) {
	if len(b.pages) == 0 {
		return nil
	}
	if err = b.write(b.end, b.pages); err != nil {
		return err
	}

	b.end += uint64(len(b.pages))
	b.pages = b.pages[:0]
	return nil
}
