package kura

const compactPageBuffer = 64 * pageSize

// compactBuilder writes packed leaves and then branch levels in offset order.
// It retains each level's child references while streaming its pages to disk.
type compactBuilder struct {
	dst       *generation
	end       uint64
	pages     []byte
	leaf      []cell
	leafBytes int
}

func (b *compactBuilder) build(it *Iterator) (root uint64, err error) {
	b.end = dataStart
	b.pages = make([]byte, 0, compactPageBuffer)
	level, err := b.writeLeaves(it)
	if err != nil {
		return 0, err
	}

	for len(level) > 1 {
		if level, err = b.writeBranches(level); err != nil {
			return 0, err
		}
	}

	if len(level) == 1 {
		root = level[0].child
	}
	if err = b.flushPages(); err != nil {
		return 0, err
	}
	if err = b.dst.values.sync(); err != nil {
		return 0, err
	}
	if err = b.dst.index.commitBuilt(root, b.end); err != nil {
		return 0, err
	}

	return root, nil
}

func (b *compactBuilder) writeLeaves(it *Iterator) (children []cell, err error) {
	for it.Next() {
		var c = cell{key: it.Key(), value: it.Value()}
		if len(c.value) > maxInlineValue {
			if c.ref, err = b.dst.values.append(c.key, c.value); err != nil {
				return nil, err
			}
			c.value = nil
		}

		var size = c.size(nodeLeaf)
		if b.leafBytes+size > nodeCapacity {
			child, err := b.writeNode(nodeLeaf, b.leaf, b.leaf[0].key)
			if err != nil {
				return nil, err
			}
			children = append(children, child)
			clear(b.leaf)
			b.leaf, b.leafBytes = b.leaf[:0], 0
		}
		b.leaf = append(b.leaf, c)
		b.leafBytes += size
	}

	if err = it.Err(); err != nil {
		return nil, err
	}
	if len(b.leaf) != 0 {
		child, err := b.writeNode(nodeLeaf, b.leaf, b.leaf[0].key)
		if err != nil {
			return nil, err
		}
		children = append(children, child)
	}

	return children, nil
}

func (b *compactBuilder) writeBranches(level []cell) (parents []cell, err error) {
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

		parent, err := b.writeNode(nodeBranch, level[:n], fence)
		if err != nil {
			return nil, err
		}
		parents = append(parents, parent)
		level = level[n:]
	}

	return parents, nil
}

func (b *compactBuilder) writeNode(kind nodeType, cells []cell, fence []byte) (child cell, err error) {
	if len(b.pages) == cap(b.pages) {
		if err = b.flushPages(); err != nil {
			return child, err
		}
	}

	var start = len(b.pages)
	var offset = b.end + uint64(start)
	if !validPageOffset(offset) {
		return child, errInvalidCommit
	}

	b.pages = b.pages[:start+pageSize]
	if err = packNode((*page)(b.pages[start:]), kind, cells); err != nil {
		return child, err
	}

	return cell{key: fence, child: offset}, nil
}

func (b *compactBuilder) flushPages() (err error) {
	if len(b.pages) == 0 {
		return nil
	}
	if err = b.dst.index.writePages(b.end, b.pages); err != nil {
		return err
	}

	b.end += uint64(len(b.pages))
	b.pages = b.pages[:0]
	return nil
}
