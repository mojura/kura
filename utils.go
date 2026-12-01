package kura

import (
	"bytes"
	"encoding/binary"
	"math"
	"slices"
)

func validPageOffset(offset uint64) (valid bool) {
	return offset >= dataStart && offset%pageSize == 0 && offset <= math.MaxInt64-pageSize
}

func keyPrefix(key []byte) (hint uint32) {
	if len(key) >= hintSize {
		return binary.BigEndian.Uint32(key)
	}

	for i, b := range key {
		hint |= uint32(b) << (8 * (hintSize - 1 - i))
	}

	return hint
}

// packNode writes sorted cells into a fresh page. Cell slices may reference
// other pages, and remain valid after this call.
func packNode(p *page, kind nodeType, cells []cell) (err error) {
	if kind != nodeLeaf && kind != nodeBranch || kind == nodeBranch && len(cells) == 0 {
		return errInvalidNode
	}

	var size = nodeHeaderSize
	for i, c := range cells {
		if !c.valid(kind) || (i > 0 && bytes.Compare(cells[i-1].key, c.key) >= 0) {
			return errInvalidNode
		}

		size += c.size(kind)
		if size > pageSize {
			return errNodeTooLarge
		}
	}

	clear(p[:])
	p[0] = byte(kind)
	binary.LittleEndian.PutUint16(p[1:3], uint16(len(cells)))
	// The directory grows forward while cell data grows backward.
	var free = pageSize
	for i, c := range cells {
		free -= c.size(kind) - slotSize
		var at = nodeHeaderSize + i*slotSize
		binary.BigEndian.PutUint32(p[at:at+hintSize], keyPrefix(c.key))
		binary.LittleEndian.PutUint16(p[at+hintSize:at+slotSize], uint16(free))
		c.encode(kind, p[free:])
	}

	binary.LittleEndian.PutUint16(p[3:5], uint16(free))
	return nil
}

func nodeSize(kind nodeType, cells []cell) (size int) {
	size = nodeHeaderSize
	for _, c := range cells {
		size += c.size(kind)
	}

	return size
}

// splitCells finds the most even byte split among the positions that leave
// both pages within capacity and preserve their key order.
func splitCells(kind nodeType, cells []cell) (i int, err error) {
	var total = nodeSize(kind, cells) - nodeHeaderSize
	var used int
	var bestGap = nodeCapacity + 1
	for j := 1; j < len(cells); j++ {
		used += cells[j-1].size(kind)
		var remaining = total - used
		if used > nodeCapacity {
			break
		}

		if remaining > nodeCapacity {
			continue
		}

		var gap = max(used, remaining) - min(used, remaining)
		if gap < bestGap {
			i = j
			bestGap = gap
		}
	}

	if i == 0 {
		return 0, errNodeTooLarge
	}

	return i, nil
}

func upsertCell(cells []cell, c cell) (out []cell) {
	i, found := slices.BinarySearchFunc(cells, c.key, func(existing cell, key []byte) int {
		return bytes.Compare(existing.key, key)
	})
	if found {
		cells[i] = c
		return cells
	}

	return slices.Insert(cells, i, c)
}
