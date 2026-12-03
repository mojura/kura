package tree

import (
	"bytes"
	"slices"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/valuelog"
)

const dirtyOffset = uint64(1) << 63

type editedNode struct {
	kind  nodeType
	cells []cell
	size  int
}

// MakeEditor starts a copy-on-write edit of an immutable root.
func MakeEditor(read Reader, root uint64) (t Editor) {
	t.read = read
	t.root = root
	return t
}

// Editor stages edits using offsets outside the on-disk address
// space. It assigns physical offsets to reachable edits in child-first order.
// Branches use an empty first fence and stable lower bounds for later children.
type Editor struct {
	read   Reader
	root   uint64
	dirty  []editedNode
	cells  []cell
	packed []byte
	logged bool
}

// Reset prepares the editor for a new copy-on-write edit while reusing its
// internal buffers.
func (t *Editor) Reset(read Reader, root uint64) {
	clear(t.dirty)
	clear(t.cells)
	t.read = read
	t.root = root
	t.dirty = t.dirty[:0]
	t.cells = t.cells[:0]
	t.packed = t.packed[:0]
	t.logged = false
}

// Apply stages a mutation in the edit.
func (t *Editor) Apply(m Mutation) (err error) {
	var (
		left, right cell
		changed     bool
	)

	if left, right, changed, err = t.edit(t.root, m); err != nil || !changed {
		return err
	}

	t.root = left.child
	if right.child != 0 {
		left.key = nil
		var cells = t.allocCells(2, 16)
		cells[0] = left
		cells[1] = right
		var size = nodeHeaderSize + left.size(nodeBranch) + right.size(nodeBranch)
		t.root = t.stage(0, editedNode{kind: nodeBranch, cells: cells, size: size})
		return nil
	}

	for t.root&dirtyOffset != 0 {
		var n = t.dirty[t.root&^dirtyOffset]
		if n.kind != nodeBranch || len(n.cells) != 1 {
			break
		}
		t.root = n.cells[0].child
	}

	return nil
}

func (t *Editor) edit(offset uint64, m Mutation) (left, right cell, changed bool, err error) {
	var n editedNode
	if n, err = t.load(offset); err != nil {
		return left, right, false, err
	}

	switch n.kind {
	case nodeBranch:
		changed, err = t.editBranch(&n, m)
	default:
		changed = t.editLeaf(&n, m)
	}
	if err != nil || !changed || len(n.cells) == 0 {
		return left, right, changed, err
	}

	if n.size > disk.PageSize {
		if right, err = t.split(&n); err != nil {
			return left, right, false, err
		}
	}

	left = cell{key: n.cells[0].key, child: t.stage(offset, n)}
	return left, right, true, nil
}

func (t *Editor) split(n *editedNode) (right cell, err error) {
	var (
		i        int
		leftSize int
	)

	if i, leftSize, err = splitCellsWithSize(n.kind, n.cells, n.size); err != nil {
		return right, err
	}

	var sibling = editedNode{
		kind:  n.kind,
		cells: n.cells[i:],
		size:  n.size - (leftSize - nodeHeaderSize),
	}
	n.cells = n.cells[:i:i]
	n.size = leftSize

	var fence = sibling.cells[0].key
	if sibling.kind == nodeBranch {
		sibling.size -= len(fence)
		sibling.cells[0].key = nil
	}

	return cell{key: fence, child: t.stage(0, sibling)}, nil
}

func (t *Editor) editBranch(n *editedNode, m Mutation) (changed bool, err error) {
	var (
		i    int
		last = len(n.cells) - 1
	)

	switch {
	case last >= 0 && bytes.Compare(m.Key, n.cells[last].key) >= 0:
		i = last
	default:
		var found bool
		i, found = findCell(n.cells[:max(last, 0)], m.Key)
		if !found && i > 0 {
			i--
		}
	}

	var left, right cell
	if left, right, changed, err = t.edit(n.cells[i].child, m); err != nil || !changed {
		return false, err
	}

	if left.child == 0 {
		n.size -= n.cells[i].size(nodeBranch)
		n.cells = slices.Delete(n.cells, i, i+1)
		if i == 0 && len(n.cells) != 0 {
			n.size -= len(n.cells[0].key)
			n.cells[0].key = nil
		}
		return true, nil
	}

	// An existing fence still routes to the left half after an edit.
	// Preserving it limits branch growth to one new fence per split.
	n.cells[i].child = left.child
	if right.child != 0 {
		n.size += right.size(nodeBranch)
		switch i == last {
		case true:
			n.cells = t.appendCell(n.cells, right)
		default:
			n.cells = t.insertCell(n.cells, i+1, right)
		}
	}

	return true, nil
}

func (t *Editor) editLeaf(n *editedNode, m Mutation) (changed bool) {
	if m.Remove {
		i, found := findCell(n.cells, m.Key)
		if !found {
			return false
		}

		n.size -= n.cells[i].size(nodeLeaf)
		n.cells = slices.Delete(n.cells, i, i+1)
		return true
	}

	var c = cell{key: m.Key, value: m.Value}
	if len(m.Value) > valuelog.InlineLimit {
		c.ref.Length = uint32(len(m.Value))
	}

	var (
		cellSize = c.size(nodeLeaf)
		last     = len(n.cells) - 1
	)

	if last < 0 {
		n.cells = t.appendCell(n.cells, c)
		n.size += cellSize
		return true
	}

	switch bytes.Compare(m.Key, n.cells[last].key) {
	case 1:
		n.cells = t.appendCell(n.cells, c)
		n.size += cellSize
		return true
	case 0:
		n.size += cellSize - n.cells[last].size(nodeLeaf)
		n.cells[last] = c
		return true
	}

	i, found := findCell(n.cells[:last], c.key)
	if found {
		n.size += cellSize - n.cells[i].size(nodeLeaf)
		n.cells[i] = c
		return true
	}

	n.cells = t.insertCell(n.cells, i, c)
	n.size += cellSize
	return true
}

func (t *Editor) load(offset uint64) (out editedNode, err error) {
	switch {
	case offset == 0:
		return editedNode{kind: nodeLeaf, size: nodeHeaderSize}, nil
	case offset&dirtyOffset != 0:
		return t.dirty[offset&^dirtyOffset], nil
	}

	var n Node
	if n, err = t.read.ReadNode(offset); err != nil {
		return out, err
	}

	out = editedNode{
		kind:  n.kind,
		cells: t.allocCells(n.count, n.count+1),
		size:  nodeHeaderSize + n.count*slotSize + disk.PageSize - n.free,
	}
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

func (t *Editor) allocCells(length, capacity int) (out []cell) {
	var (
		start = len(t.cells)
		end   = start + capacity
	)

	if end > cap(t.cells) {
		var grow = max(cap(t.cells)*2, capacity, 1024)
		t.cells = make([]cell, 0, grow)
		start = 0
		end = capacity
	}

	out = t.cells[start : start+length : end]
	t.cells = t.cells[:end]
	return out
}

func (t *Editor) appendCell(cells []cell, c cell) (out []cell) {
	if len(cells) < cap(cells) {
		return append(cells, c)
	}

	var capacity = max(len(cells)*2, 16)
	out = t.allocCells(len(cells)+1, capacity)
	copy(out, cells)
	out[len(cells)] = c
	return out
}

func (t *Editor) insertCell(cells []cell, i int, c cell) (out []cell) {
	if len(cells) < cap(cells) {
		cells = cells[:len(cells)+1]
		copy(cells[i+1:], cells[i:])
		cells[i] = c
		return cells
	}

	var capacity = max(len(cells)*2, 16)
	out = t.allocCells(len(cells)+1, capacity)
	copy(out[:i], cells[:i])
	out[i] = c
	copy(out[i+1:], cells[i:])
	return out
}

func (t *Editor) stage(offset uint64, n editedNode) (staged uint64) {
	if offset&dirtyOffset != 0 {
		t.dirty[offset&^dirtyOffset] = n
		return offset
	}

	staged = dirtyOffset | uint64(len(t.dirty))
	t.dirty = append(t.dirty, n)
	return staged
}

// Encode assigns offsets to the reachable pages and appends their external values.
func (t *Editor) Encode(nextOffset uint64, appendValue func([]byte, []byte) (valuelog.Ref, error)) (root uint64, pages []byte, logged bool, err error) {
	t.packed = slices.Grow(t.packed[:0], len(t.dirty)*disk.PageSize)
	t.logged = false
	if root, err = t.flatten(t.root, nextOffset, appendValue); err != nil {
		return 0, nil, false, err
	}

	return root, t.packed, t.logged, nil
}

func (t *Editor) flatten(offset, nextOffset uint64, appendValue func([]byte, []byte) (valuelog.Ref, error)) (physical uint64, err error) {
	if offset&dirtyOffset == 0 {
		return offset, nil
	}

	var n = t.dirty[offset&^dirtyOffset]
	for i := range n.cells {
		var c = &n.cells[i]
		switch {
		case n.kind == nodeBranch:
			c.child, err = t.flatten(c.child, nextOffset, appendValue)
		case c.ref.Length != 0 && c.value != nil:
			c.ref, err = appendValue(c.key, c.value)
			c.value = nil
			t.logged = true
		}
		if err != nil {
			return 0, err
		}
	}

	var start = len(t.packed)
	physical = nextOffset + uint64(start)
	if !disk.ValidOffset(physical) {
		return 0, disk.ErrInvalidCommit
	}

	var end = start + disk.PageSize
	if end > cap(t.packed) {
		t.packed = slices.Grow(t.packed, disk.PageSize)
	}
	t.packed = t.packed[:end]
	if err = packNode((*disk.Page)(t.packed[start:end]), n.kind, n.cells); err != nil {
		return 0, err
	}

	return physical, nil
}
