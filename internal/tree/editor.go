package tree

import (
	"bytes"
	"errors"
	"runtime"
	"slices"
	"sync"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/valuelog"
)

const (
	dirtyOffset     = uint64(1) << 63
	dirtySubShift   = 56
	dirtySubMask    = uint64(0x7f) << dirtySubShift
	dirtyIndexMask  = (uint64(1) << dirtySubShift) - 1
	parallelEditMin = 256
	parallelPackMin = 64
	maxEditWorkers  = 4
	maxPackWorkers  = 4
)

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
	read           Reader
	root           uint64
	subTag         uint64
	dirty          []editedNode
	cells          []cell
	packed         []byte
	offsets        []uint64
	retired        []uint64
	extra          []cell
	tasks          []packTask
	branchTasks    []branchEditTask
	subs           []*Editor
	deadValueBytes uint64
	logged         bool
	preLogged      bool
}

// Reset prepares the editor for a new copy-on-write edit while reusing its
// internal buffers.
func (t *Editor) Reset(read Reader, root uint64) {
	clear(t.dirty)
	clear(t.cells)
	clear(t.extra)
	t.read = read
	t.root = root
	t.dirty = t.dirty[:0]
	t.cells = t.cells[:0]
	t.packed = t.packed[:0]
	t.offsets = t.offsets[:0]
	t.retired = t.retired[:0]
	t.extra = t.extra[:0]
	t.tasks = t.tasks[:0]
	t.branchTasks = t.branchTasks[:0]
	for _, sub := range t.subs {
		sub.Reset(read, 0)
	}

	t.deadValueBytes = 0
	t.logged = false
	t.preLogged = false
}

// Retired returns the unique physical page offsets replaced, emptied, or
// collapsed during the current edit. The slice stays valid until Reset.
func (t *Editor) Retired() (offsets []uint64) {
	return t.retired
}

// DeadValueBytes returns the total value-log bytes made unreachable by
// overwrites and deletes during the current edit.
func (t *Editor) DeadValueBytes() (n uint64) {
	return t.deadValueBytes
}

// Apply stages a mutation in the edit.
func (t *Editor) Apply(m Mutation) (err error) {
	var (
		left, right cell
		changed     bool
	)

	if left, right, changed, err = t.edit(t.root, m, 0); err != nil || !changed {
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
		var n = t.dirtyNode(t.root)
		if n.kind != nodeBranch || len(n.cells) != 1 {
			break
		}
		t.root = n.cells[0].child
	}

	return nil
}

// ApplySorted stages a slice of mutations sorted in ascending key order (with
// any duplicate keys ordered chronologically) in a single top-down pass.
func (t *Editor) ApplySorted(muts []Mutation) (err error) {
	if len(muts) == 0 {
		return nil
	}

	if len(muts) >= parallelEditMin && t.root != 0 && runtime.GOMAXPROCS(0) > 1 {
		var handled bool
		if handled, err = t.applySortedParallel(muts); err != nil || handled {
			return err
		}
	}

	var (
		left, right cell
		extraCount  int
		changed     bool
	)

	if left, right, extraCount, changed, err = t.editSorted(t.root, muts, 0); err != nil || !changed {
		return err
	}

	return t.finishRootSorted(left, right, extraCount)
}

func (t *Editor) finishRootSorted(left, right cell, extraCount int) (err error) {
	if right.child == 0 {
		t.root = left.child
		for t.root&dirtyOffset != 0 {
			var n = t.dirtyNode(t.root)
			if n.kind != nodeBranch || len(n.cells) != 1 {
				break
			}
			t.root = n.cells[0].child
		}

		return nil
	}

	return t.buildRootBranches(left, right, extraCount)
}

func (t *Editor) applySortedParallel(muts []Mutation) (handled bool, err error) {
	var n editedNode
	if n, err = t.load(t.root); err != nil {
		return false, err
	}
	if n.kind != nodeBranch || len(n.cells) < maxEditWorkers*2 {
		return false, nil
	}
	for _, c := range n.cells {
		if c.child&dirtyOffset != 0 {
			return false, nil
		}
	}

	t.branchTasks = t.branchTasks[:0]
	var (
		mIdx int
		i    int
	)

	for mIdx < len(muts) {
		var key = muts[mIdx].Key
		if i+1 < len(n.cells) && bytes.Compare(key, n.cells[i+1].key) >= 0 {
			var pos, found = findCell(n.cells[i+1:], key)
			switch found {
			case true:
				i += 1 + pos
			default:
				i += pos
			}
		}

		var end = len(muts)
		if i+1 < len(n.cells) {
			var fence = n.cells[i+1].key
			switch {
			case mIdx+1 == len(muts) || bytes.Compare(muts[mIdx+1].Key, fence) >= 0:
				end = mIdx + 1
			default:
				var rel, _ = slices.BinarySearchFunc(muts[mIdx+1:], fence, func(m Mutation, target []byte) int {
					return bytes.Compare(m.Key, target)
				})
				end = mIdx + 1 + rel
			}
		}

		t.branchTasks = append(t.branchTasks, branchEditTask{
			childIdx: i,
			mutStart: mIdx,
			mutEnd:   end,
		})
		mIdx = end
		i++
	}

	if len(t.branchTasks) < maxEditWorkers*2 {
		return false, nil
	}

	var workers = min(maxEditWorkers, runtime.GOMAXPROCS(0), len(t.branchTasks))
	t.ensureSubs(workers)

	var (
		wg   sync.WaitGroup
		errs [maxEditWorkers]error
	)

	wg.Add(workers)
	for w := range workers {
		var (
			from = w * len(t.branchTasks) / workers
			to   = (w + 1) * len(t.branchTasks) / workers
			sub  = t.subs[w]
		)

		go func(id, startTask, endTask int, s *Editor) {
			defer wg.Done()
			for k := startTask; k < endTask; k++ {
				var tk = &t.branchTasks[k]
				tk.subID = uint8(id + 1)
				var extraBefore = len(s.extra)
				var left, right, extraCount, changed, editErr = s.editSorted(n.cells[tk.childIdx].child, muts[tk.mutStart:tk.mutEnd], 1)
				if editErr != nil {
					errs[id] = editErr
					return
				}
				tk.left = left
				tk.right = right
				tk.extraStart = extraBefore
				tk.extraCount = extraCount
				tk.changed = changed
			}
		}(w, from, to, sub)
	}

	wg.Wait()
	if err = errors.Join(errs[:workers]...); err != nil {
		return true, err
	}

	var (
		changed     bool
		structural  bool
		addedSplits int
	)

	for w := range workers {
		t.retired = append(t.retired, t.subs[w].retired...)
		t.deadValueBytes += t.subs[w].deadValueBytes
		if t.subs[w].preLogged {
			t.preLogged = true
		}
	}

	for j := range t.branchTasks {
		var tk = &t.branchTasks[j]
		if !tk.changed {
			continue
		}
		changed = true
		if tk.left.child == 0 || tk.right.child != 0 {
			structural = true
			addedSplits += tk.extraCount
			if tk.right.child != 0 {
				addedSplits++
			}
		}
	}

	if !changed {
		return true, nil
	}

	switch structural {
	case false:
		for j := range t.branchTasks {
			var tk = &t.branchTasks[j]
			if tk.changed {
				n.cells[tk.childIdx].child = tk.left.child
			}
		}
	default:
		var out = t.allocCells(0, len(n.cells)+addedSplits)
		var (
			cellPos int
			taskPos int
		)

		for cellPos < len(n.cells) {
			if taskPos < len(t.branchTasks) && t.branchTasks[taskPos].childIdx == cellPos {
				var tk = &t.branchTasks[taskPos]
				taskPos++
				if !tk.changed {
					out = append(out, n.cells[cellPos])
					cellPos++
					continue
				}
				if tk.left.child == 0 {
					cellPos++
					continue
				}
				out = append(out, cell{key: n.cells[cellPos].key, child: tk.left.child})
				if tk.right.child != 0 {
					out = append(out, tk.right)
					if tk.extraCount > 0 {
						var sub = t.subs[tk.subID-1]
						out = append(out, sub.extra[tk.extraStart:tk.extraStart+tk.extraCount]...)
					}
				}
				cellPos++
				continue
			}

			out = append(out, n.cells[cellPos])
			cellPos++
		}

		if len(out) == 0 {
			t.retirePhysical(t.root)
			t.root = 0
			return true, nil
		}

		out[0].key = nil
		var size = nodeHeaderSize
		for _, c := range out {
			size += c.size(nodeBranch)
		}

		n.cells = out
		n.size = size
	}

	var left, right, extraCount, finishErr = t.finishEdited(t.root, n)
	if finishErr != nil {
		return true, finishErr
	}

	return true, t.finishRootSorted(left, right, extraCount)
}

func (t *Editor) ensureSubs(workers int) {
	for i := 0; i < workers && i < len(t.subs); i++ {
		t.subs[i].read = t.read
	}

	for len(t.subs) < workers {
		var id = len(t.subs) + 1
		var sub = &Editor{
			read:   t.read,
			subTag: uint64(id) << dirtySubShift,
		}
		t.subs = append(t.subs, sub)
	}
}

func (t *Editor) buildRootBranches(left, right cell, extraCount int) (err error) {
	var total = 2 + extraCount
	var level = t.allocCells(total, max(total, 16))
	level[0] = left
	level[1] = right
	if extraCount > 0 {
		var start = len(t.extra) - extraCount
		copy(level[2:], t.extra[start:])
		clear(t.extra[start:])
		t.extra = t.extra[:start]
	}

	for len(level) > 1 {
		level[0].key = nil
		var size = nodeHeaderSize
		for _, c := range level {
			size += c.size(nodeBranch)
		}

		var n = editedNode{kind: nodeBranch, cells: level, size: size}
		var bLeft, bRight, bExtra, finishErr = t.finishEdited(0, n)
		if finishErr != nil {
			return finishErr
		}
		if bRight.child == 0 {
			t.root = bLeft.child
			return nil
		}

		var nextTotal = 2 + bExtra
		level = t.allocCells(nextTotal, max(nextTotal, 16))
		level[0] = bLeft
		level[1] = bRight
		if bExtra > 0 {
			var start = len(t.extra) - bExtra
			copy(level[2:], t.extra[start:])
			clear(t.extra[start:])
			t.extra = t.extra[:start]
		}
	}

	t.root = level[0].child
	return nil
}

func (t *Editor) editSorted(offset uint64, muts []Mutation, depth int) (left, right cell, extraCount int, changed bool, err error) {
	if depth >= maxTreeDepth {
		return left, right, 0, false, errInvalidNode
	}

	var n editedNode
	if n, err = t.load(offset); err != nil {
		return left, right, 0, false, err
	}

	switch n.kind {
	case nodeBranch:
		changed, err = t.editBranchSorted(&n, muts, depth)
	default:
		for _, m := range muts {
			if t.editLeaf(&n, m) {
				changed = true
			}
		}
	}

	if err != nil || !changed {
		return left, right, 0, false, err
	}
	if len(n.cells) == 0 {
		t.retirePhysical(offset)
		return left, right, 0, true, nil
	}

	left, right, extraCount, err = t.finishEdited(offset, n)
	if err != nil {
		return left, right, 0, false, err
	}

	return left, right, extraCount, true, nil
}

func (t *Editor) editBranchSorted(n *editedNode, muts []Mutation, depth int) (changed bool, err error) {
	var (
		mIdx int
		i    int
	)

	for mIdx < len(muts) {
		var key = muts[mIdx].Key
		if i+1 < len(n.cells) && bytes.Compare(key, n.cells[i+1].key) >= 0 {
			var pos, found = findCell(n.cells[i+1:], key)
			switch found {
			case true:
				i += 1 + pos
			default:
				i += pos
			}
		}

		var end = len(muts)
		if i+1 < len(n.cells) {
			var fence = n.cells[i+1].key
			switch {
			case mIdx+1 == len(muts) || bytes.Compare(muts[mIdx+1].Key, fence) >= 0:
				end = mIdx + 1
			default:
				var rel, found = slices.BinarySearchFunc(muts[mIdx+1:], fence, func(m Mutation, target []byte) int {
					return bytes.Compare(m.Key, target)
				})
				_ = found
				end = mIdx + 1 + rel
			}
		}

		var (
			cLeft, cRight cell
			cExtra        int
			childChanged  bool
		)

		if cLeft, cRight, cExtra, childChanged, err = t.editSorted(n.cells[i].child, muts[mIdx:end], depth+1); err != nil {
			return false, err
		}
		mIdx = end
		if !childChanged {
			i++
			continue
		}

		changed = true
		if cLeft.child == 0 {
			n.size -= n.cells[i].size(nodeBranch)
			n.cells = slices.Delete(n.cells, i, i+1)
			if i == 0 && len(n.cells) != 0 {
				n.size -= len(n.cells[0].key)
				n.cells[0].key = nil
			}
			continue
		}

		n.cells[i].child = cLeft.child
		if cRight.child == 0 {
			i++
			continue
		}

		if cExtra == 0 {
			n.size += cRight.size(nodeBranch)
			switch i == len(n.cells)-1 {
			case true:
				n.cells = t.appendCell(n.cells, cRight)
			default:
				n.cells = t.insertCell(n.cells, i+1, cRight)
			}
			i += 2
			continue
		}

		var (
			insertCount = 1 + cExtra
			extraStart  = len(t.extra) - cExtra
			addedSize   = cRight.size(nodeBranch)
		)

		for _, c := range t.extra[extraStart:] {
			addedSize += c.size(nodeBranch)
		}

		n.size += addedSize

		var (
			oldLen = len(n.cells)
			needed = oldLen + insertCount
		)

		switch needed <= cap(n.cells) {
		case true:
			n.cells = n.cells[:needed]
			copy(n.cells[i+1+insertCount:], n.cells[i+1:oldLen])
		default:
			var grown = t.allocCells(needed, max(needed, oldLen*2, 16))
			copy(grown[:i+1], n.cells[:i+1])
			copy(grown[i+1+insertCount:], n.cells[i+1:])
			n.cells = grown
		}

		n.cells[i+1] = cRight
		copy(n.cells[i+2:], t.extra[extraStart:])
		clear(t.extra[extraStart:])
		t.extra = t.extra[:extraStart]
		i += 1 + insertCount
	}

	return changed, nil
}

func (t *Editor) finishEdited(offset uint64, n editedNode) (left, right cell, extraCount int, err error) {
	if n.size <= disk.PageSize {
		t.retirePhysical(offset)
		return cell{key: n.cells[0].key, child: t.stage(offset, n)}, right, 0, nil
	}

	if n.size <= 2*nodeCapacity+nodeHeaderSize {
		if right, err = t.split(&n); err == nil {
			t.retirePhysical(offset)
			return cell{key: n.cells[0].key, child: t.stage(offset, n)}, right, 0, nil
		}
		if !errors.Is(err, errNodeTooLarge) {
			return left, right, 0, err
		}
	}

	var (
		cells  = n.cells
		rem    = n.size
		first  = true
		staged uint64
	)

	for rem > disk.PageSize {
		var splitIdx, chunkSize int
		if rem <= 2*nodeCapacity+nodeHeaderSize {
			var splitErr error
			if splitIdx, chunkSize, splitErr = splitCellsWithSize(n.kind, cells, rem); splitErr != nil && !errors.Is(splitErr, errNodeTooLarge) {
				return left, right, 0, splitErr
			}
		}
		if splitIdx == 0 {
			var used = nodeHeaderSize
			for splitIdx < len(cells)-1 {
				var cs = cells[splitIdx].size(n.kind)
				if used+cs > disk.PageSize {
					break
				}
				used += cs
				splitIdx++
			}

			if splitIdx == 0 {
				return left, right, 0, errNodeTooLarge
			}
			chunkSize = used
		}

		var chunk = editedNode{
			kind:  n.kind,
			cells: cells[:splitIdx:splitIdx],
			size:  chunkSize,
		}
		cells = cells[splitIdx:]
		rem -= chunkSize - nodeHeaderSize

		var fence = chunk.cells[0].key
		switch first {
		case true:
			first = false
			t.retirePhysical(offset)
			staged = t.stage(offset, chunk)
			left = cell{key: fence, child: staged}
		default:
			if chunk.kind == nodeBranch {
				chunk.size -= len(fence)
				chunk.cells[0].key = nil
			}
			var c = cell{key: fence, child: t.stage(0, chunk)}
			switch right.child {
			case 0:
				right = c
			default:
				t.extra = append(t.extra, c)
				extraCount++
			}
		}
	}

	var tail = editedNode{
		kind:  n.kind,
		cells: cells,
		size:  rem,
	}
	var fence = tail.cells[0].key
	if tail.kind == nodeBranch {
		tail.size -= len(fence)
		tail.cells[0].key = nil
	}
	var c = cell{key: fence, child: t.stage(0, tail)}
	switch right.child {
	case 0:
		right = c
	default:
		t.extra = append(t.extra, c)
		extraCount++
	}

	return left, right, extraCount, nil
}

func (t *Editor) edit(offset uint64, m Mutation, depth int) (left, right cell, changed bool, err error) {
	if depth >= maxTreeDepth {
		return left, right, false, errInvalidNode
	}

	var n editedNode
	if n, err = t.load(offset); err != nil {
		return left, right, false, err
	}

	switch n.kind {
	case nodeBranch:
		changed, err = t.editBranch(&n, m, depth)
	default:
		changed = t.editLeaf(&n, m)
	}
	if err != nil || !changed {
		return left, right, false, err
	}
	if len(n.cells) == 0 {
		t.retirePhysical(offset)
		return left, right, true, nil
	}

	if n.size > disk.PageSize {
		if right, err = t.split(&n); err != nil {
			return left, right, false, err
		}
	}

	t.retirePhysical(offset)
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

func (t *Editor) editBranch(n *editedNode, m Mutation, depth int) (changed bool, err error) {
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
	if left, right, changed, err = t.edit(n.cells[i].child, m, depth+1); err != nil || !changed {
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
		var i, found = findCell(n.cells, m.Key)
		if !found {
			return false
		}

		t.accountDeadValue(n.cells[i])
		n.size -= n.cells[i].size(nodeLeaf)
		n.cells = slices.Delete(n.cells, i, i+1)
		return true
	}

	var c cell
	switch m.HasRef {
	case true:
		c = cell{key: m.Key, ref: m.Ref}
		t.preLogged = true
	default:
		c = cell{key: m.Key, value: m.Value}
		if len(m.Value) > valuelog.InlineLimit {
			c.ref.Length = uint32(len(m.Value))
		}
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
		t.accountDeadValue(n.cells[last])
		n.size += cellSize - n.cells[last].size(nodeLeaf)
		n.cells[last] = c
		return true
	}

	var i, found = findCell(n.cells[:last], c.key)
	if found {
		t.accountDeadValue(n.cells[i])
		n.size += cellSize - n.cells[i].size(nodeLeaf)
		n.cells[i] = c
		return true
	}

	n.cells = t.insertCell(n.cells, i, c)
	n.size += cellSize
	return true
}

func (t *Editor) accountDeadValue(old cell) {
	if old.ref.Length > 0 && old.value == nil {
		t.deadValueBytes += uint64(valuelog.HeaderSize + len(old.key) + int(old.ref.Length))
	}
}

func (t *Editor) load(offset uint64) (out editedNode, err error) {
	switch {
	case offset == 0:
		return editedNode{kind: nodeLeaf, size: nodeHeaderSize}, nil
	case offset&dirtyOffset != 0:
		return t.dirtyNode(offset), nil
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
	if err = n.decodeCells(out.cells, offset); err != nil {
		return editedNode{}, err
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

func (t *Editor) ownerFor(offset uint64) (owner *Editor) {
	var subID = int((offset & dirtySubMask) >> dirtySubShift)
	if subID == 0 {
		return t
	}

	return t.subs[subID-1]
}

func (t *Editor) dirtyNode(offset uint64) (n editedNode) {
	return t.ownerFor(offset).dirty[offset&dirtyIndexMask]
}

func (t *Editor) retirePhysical(offset uint64) {
	if offset != 0 && offset&dirtyOffset == 0 {
		t.retired = append(t.retired, offset)
	}
}

func (t *Editor) stage(offset uint64, n editedNode) (staged uint64) {
	if offset&dirtyOffset != 0 {
		t.ownerFor(offset).dirty[offset&dirtyIndexMask] = n
		return offset
	}

	staged = dirtyOffset | t.subTag | uint64(len(t.dirty))
	t.dirty = append(t.dirty, n)
	return staged
}

// Encode assigns sequential offsets starting at nextOffset to the reachable
// pages and appends their external values.
func (t *Editor) Encode(nextOffset uint64, appendValue func([]byte, []byte) (valuelog.Ref, error)) (root uint64, pages []byte, logged bool, err error) {
	var alloc = disk.MakePageAllocator(nil, nextOffset)
	root, _, pages, logged, err = t.EncodePages(&alloc, appendValue)
	return root, pages, logged, err
}

// EncodePages assigns physical offsets from alloc to reachable pages in
// child-first order and appends their external values.
func (t *Editor) EncodePages(alloc *disk.PageAllocator, appendValue func([]byte, []byte) (valuelog.Ref, error)) (root uint64, offsets []uint64, pages []byte, logged bool, err error) {
	if root, offsets, logged, err = t.PlanPages(alloc, appendValue); err != nil {
		return 0, nil, nil, false, err
	}
	if pages, err = t.PackPages(); err != nil {
		return 0, nil, nil, false, err
	}

	return root, offsets, pages, logged, nil
}

// PlanPages walks reachable dirty nodes in child-first order, appends external
// values, and assigns physical page offsets without packing page bytes yet.
func (t *Editor) PlanPages(alloc *disk.PageAllocator, appendValue func([]byte, []byte) (valuelog.Ref, error)) (root uint64, offsets []uint64, logged bool, err error) {
	t.offsets = t.offsets[:0]
	t.tasks = t.tasks[:0]
	t.logged = t.preLogged
	if root, err = t.flatten(t.root, alloc, appendValue); err != nil {
		return 0, nil, false, err
	}

	return root, t.offsets, t.logged, nil
}

// PackPages encodes all planned pages into a contiguous byte slice.
func (t *Editor) PackPages() (pages []byte, err error) {
	var totalBytes = len(t.tasks) * disk.PageSize
	t.packed = slices.Grow(t.packed[:0], totalBytes)[:totalBytes]
	if err = t.packPlanned(); err != nil {
		return nil, err
	}

	return t.packed, nil
}

func (t *Editor) flatten(offset uint64, alloc *disk.PageAllocator, appendValue func([]byte, []byte) (valuelog.Ref, error)) (physical uint64, err error) {
	if offset&dirtyOffset == 0 {
		return offset, nil
	}

	var (
		subID    = uint8((offset & dirtySubMask) >> dirtySubShift)
		dirtyIdx = offset & dirtyIndexMask
		owner    = t.ownerFor(offset)
		n        = owner.dirty[dirtyIdx]
	)

	if err = validatePlannedNode(n); err != nil {
		return 0, err
	}

	for i := range n.cells {
		var c = &n.cells[i]
		switch {
		case n.kind == nodeBranch:
			c.child, err = t.flatten(c.child, alloc, appendValue)
			if err == nil && !disk.ValidOffset(c.child) {
				err = errInvalidNode
			}
		case c.ref.Length != 0 && c.value != nil:
			c.ref, err = appendValue(c.key, c.value)
			c.value = nil
			t.logged = true
		}
		if err != nil {
			return 0, err
		}
	}

	physical = alloc.Next()
	if !disk.ValidOffset(physical) {
		return 0, disk.ErrInvalidCommit
	}

	var slot = len(t.tasks)
	t.tasks = append(t.tasks, packTask{subID: subID, dirtyIdx: uint32(dirtyIdx), slot: slot})
	t.offsets = append(t.offsets, physical)
	return physical, nil
}

func (t *Editor) packPlanned() (err error) {
	var count = len(t.tasks)
	if count == 0 {
		return nil
	}
	if count < parallelPackMin || runtime.GOMAXPROCS(0) <= 1 {
		for _, task := range t.tasks {
			var owner = t
			if task.subID != 0 {
				owner = t.subs[task.subID-1]
			}

			var (
				n     = owner.dirty[task.dirtyIdx]
				start = task.slot * disk.PageSize
				p     = (*disk.Page)(t.packed[start : start+disk.PageSize])
			)

			if err = packSortedNode(p, n.kind, n.cells, n.size); err != nil {
				return err
			}
		}

		return nil
	}

	var workers = min(maxPackWorkers, runtime.GOMAXPROCS(0), count)
	var (
		wg   sync.WaitGroup
		errs [maxPackWorkers]error
	)

	wg.Add(workers)
	for w := range workers {
		var (
			from = w * count / workers
			to   = (w + 1) * count / workers
		)

		go func(id, startIdx, endIdx int) {
			defer wg.Done()
			for i := startIdx; i < endIdx; i++ {
				var task = t.tasks[i]
				var owner = t
				if task.subID != 0 {
					owner = t.subs[task.subID-1]
				}

				var (
					n     = owner.dirty[task.dirtyIdx]
					start = task.slot * disk.PageSize
					p     = (*disk.Page)(t.packed[start : start+disk.PageSize])
				)

				if packErr := packSortedNode(p, n.kind, n.cells, n.size); packErr != nil {
					errs[id] = packErr
					return
				}
			}
		}(w, from, to)
	}

	wg.Wait()
	return errors.Join(errs[:workers]...)
}
