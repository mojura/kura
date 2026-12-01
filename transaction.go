package kura

import "slices"

const dirtyOffset = uint64(1) << 63

type mutation struct {
	key    []byte
	value  []byte
	remove bool
}

type editedNode struct {
	kind  nodeType
	cells []cell
}

func makeTransaction(s *snapshot) (t transaction) {
	return transaction{generation: s.generation, root: s.root}
}

// The transaction stages edits using offsets outside the on-disk address
// space. It assigns physical offsets to reachable edits in child-first order.
// Branches use an empty first fence and stable lower bounds for later children.
type transaction struct {
	generation *generation
	root       uint64
	dirty      []editedNode
	packed     []byte
	logged     bool
}

func (t *transaction) apply(m mutation) (err error) {
	left, right, changed, err := t.edit(t.root, m)
	if err != nil || !changed {
		return err
	}

	t.root = left.child
	if right.child != 0 {
		left.key = nil
		t.root = t.stage(0, editedNode{kind: nodeBranch, cells: []cell{left, right}})
		return nil
	}

	for t.root&dirtyOffset != 0 {
		n := t.dirty[t.root&^dirtyOffset]
		if n.kind != nodeBranch || len(n.cells) != 1 {
			break
		}
		t.root = n.cells[0].child
	}

	return nil
}

func (t *transaction) edit(offset uint64, m mutation) (left, right cell, changed bool, err error) {
	n, err := t.load(offset)
	if err != nil {
		return left, right, false, err
	}

	if n.kind == nodeBranch {
		changed, err = t.editBranch(&n, m)
	} else {
		changed = t.editLeaf(&n, m)
	}
	if err != nil || !changed || len(n.cells) == 0 {
		return left, right, changed, err
	}

	if nodeSize(n.kind, n.cells) > pageSize {
		i, err := splitCells(n.kind, n.cells)
		if err != nil {
			return left, right, false, err
		}

		sibling := editedNode{kind: n.kind, cells: n.cells[i:]}
		n.cells = n.cells[:i:i]
		var fence = sibling.cells[0].key
		if sibling.kind == nodeBranch {
			sibling.cells[0].key = nil
		}
		right = cell{key: fence, child: t.stage(0, sibling)}
	}

	left = cell{key: n.cells[0].key, child: t.stage(offset, n)}
	return left, right, true, nil
}

func (t *transaction) editBranch(n *editedNode, m mutation) (changed bool, err error) {
	i, found := findCell(n.cells, m.key)
	if !found && i > 0 {
		i--
	}

	left, right, changed, err := t.edit(n.cells[i].child, m)
	if err != nil || !changed {
		return false, err
	}

	if left.child == 0 {
		n.cells = slices.Delete(n.cells, i, i+1)
		if i == 0 && len(n.cells) != 0 {
			n.cells[0].key = nil
		}
		return true, nil
	}

	// An existing fence still routes to the left half after an edit.
	// Preserving it limits branch growth to one new fence per split.
	n.cells[i].child = left.child
	if right.child != 0 {
		n.cells = slices.Insert(n.cells, i+1, right)
	}

	return true, nil
}

func (t *transaction) editLeaf(n *editedNode, m mutation) (changed bool) {
	if m.remove {
		i, found := findCell(n.cells, m.key)
		if !found {
			return false
		}

		n.cells = slices.Delete(n.cells, i, i+1)
		return true
	}

	c := cell{key: m.key, value: m.value}
	if len(m.value) > maxInlineValue {
		c.ref.length = uint32(len(m.value))
	}

	n.cells = upsertCell(n.cells, c)
	return true
}

func (t *transaction) load(offset uint64) (out editedNode, err error) {
	switch {
	case offset == 0:
		return editedNode{kind: nodeLeaf}, nil
	case offset&dirtyOffset != 0:
		return t.dirty[offset&^dirtyOffset], nil
	}

	n, err := t.generation.readNode(offset)
	if err != nil {
		return out, err
	}

	out = editedNode{kind: n.kind, cells: make([]cell, n.count, n.count+1)}
	for i := range out.cells {
		if out.cells[i], err = n.cell(i); err != nil {
			return editedNode{}, err
		}

		if out.cells[i].child >= offset {
			return editedNode{}, errInvalidNode
		}
	}

	return out, nil
}

func (t *transaction) stage(offset uint64, n editedNode) (staged uint64) {
	if offset&dirtyOffset != 0 {
		t.dirty[offset&^dirtyOffset] = n
		return offset
	}

	staged = dirtyOffset | uint64(len(t.dirty))
	t.dirty = append(t.dirty, n)
	return staged
}

func (t *transaction) commit() (root uint64, err error) {
	if root, err = t.flatten(t.root); err != nil {
		return 0, err
	}

	if t.logged {
		if err = t.generation.values.sync(); err != nil {
			return 0, err
		}
	}

	if root != t.generation.index.meta.rootPageOffset {
		if err = t.generation.index.commit(root, t.packed); err != nil {
			return 0, err
		}
	}

	return root, nil
}

func (t *transaction) flatten(offset uint64) (physical uint64, err error) {
	if offset&dirtyOffset == 0 {
		return offset, nil
	}

	n := t.dirty[offset&^dirtyOffset]
	for i := range n.cells {
		c := &n.cells[i]
		switch {
		case n.kind == nodeBranch:
			c.child, err = t.flatten(c.child)
		case c.ref.length != 0 && c.value != nil:
			c.ref, err = t.generation.values.append(c.key, c.value)
			c.value = nil
			t.logged = true
		}
		if err != nil {
			return 0, err
		}
	}

	var start = len(t.packed)
	physical = t.generation.index.nextOffset + uint64(start)
	if !validPageOffset(physical) {
		return 0, errInvalidCommit
	}

	t.packed = append(t.packed, make([]byte, pageSize)...)
	if err = packNode((*page)(t.packed[start:]), n.kind, n.cells); err != nil {
		return 0, err
	}

	return physical, nil
}
