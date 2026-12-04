package tree

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/valuelog"
)

func decodeNodeError(offset uint64, err error) (out error) {
	return fmt.Errorf("decode tree page at offset %d: %w", offset, err)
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
func packNode(p *disk.Page, kind nodeType, cells []cell) (err error) {
	if kind != nodeLeaf && kind != nodeBranch || kind == nodeBranch && len(cells) == 0 {
		return errInvalidNode
	}

	var size = nodeHeaderSize
	for i, c := range cells {
		if !c.valid(kind) || (i > 0 && bytes.Compare(cells[i-1].key, c.key) >= 0) {
			return errInvalidNode
		}

		size += c.size(kind)
		if size > disk.PageSize {
			return errNodeTooLarge
		}
	}

	p[0] = byte(kind)
	binary.LittleEndian.PutUint16(p[1:3], uint16(len(cells)))
	p[5], p[6], p[7] = 0, 0, 0
	// The directory grows forward while cell data grows backward.
	var free = disk.PageSize
	for i, c := range cells {
		free -= c.size(kind) - slotSize
		var at = nodeHeaderSize + i*slotSize
		binary.BigEndian.PutUint32(p[at:at+hintSize], keyPrefix(c.key))
		binary.LittleEndian.PutUint16(p[at+hintSize:at+slotSize], uint16(free))
		c.encode(kind, p[free:])
	}

	clear(p[nodeHeaderSize+len(cells)*slotSize : free])
	binary.LittleEndian.PutUint16(p[3:5], uint16(free))
	return nil
}

// packSortedNode writes valid, strictly sorted cells into a page in a single pass.
// Callers must guarantee cells are strictly sorted and valid for kind.
func packSortedNode(p *disk.Page, kind nodeType, cells []cell, usedSize int) (err error) {
	if (kind != nodeLeaf && kind != nodeBranch) || (kind == nodeBranch && len(cells) == 0) {
		return errInvalidNode
	}

	if usedSize < nodeHeaderSize || usedSize > disk.PageSize {
		return errNodeTooLarge
	}

	var (
		buf    = p[:disk.PageSize]
		dirEnd = nodeHeaderSize + len(cells)*slotSize
		free   = disk.PageSize
	)

	if dirEnd > disk.PageSize {
		return errNodeTooLarge
	}

	var dir = buf[nodeHeaderSize:dirEnd]
	for _, c := range cells {
		if len(c.key) > MaxKeySize {
			return errInvalidNode
		}

		var (
			payload = c.payloadSize(kind)
			prev    = free
		)

		free -= payload
		if free < dirEnd || free > prev || prev > disk.PageSize {
			return errNodeTooLarge
		}

		if len(dir) < slotSize {
			return errNodeTooLarge
		}

		binary.BigEndian.PutUint32(dir[:hintSize], keyPrefix(c.key))
		binary.LittleEndian.PutUint16(dir[hintSize:slotSize], uint16(free))
		dir = dir[slotSize:]
		c.encode(kind, buf[free:prev])
	}

	if free < dirEnd || free > disk.PageSize {
		return errNodeTooLarge
	}

	clear(buf[dirEnd:free])
	buf[0] = byte(kind)
	binary.LittleEndian.PutUint16(buf[1:3], uint16(len(cells)))
	binary.LittleEndian.PutUint16(buf[3:5], uint16(free))
	buf[5], buf[6], buf[7] = 0, 0, 0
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
	i, _, err = splitCellsWithSize(kind, cells, nodeSize(kind, cells))
	return i, err
}

func splitCellsWithSize(kind nodeType, cells []cell, size int) (i, leftSize int, err error) {
	var (
		total   = size - nodeHeaderSize
		used    int
		bestGap = nodeCapacity + 1
	)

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
			leftSize = nodeHeaderSize + used
			bestGap = gap
		}
	}

	if i == 0 {
		return 0, 0, errNodeTooLarge
	}

	return i, leftSize, nil
}

func upsertCell(cells []cell, c cell) (out []cell) {
	i, found := findCell(cells, c.key)
	if found {
		cells[i] = c
		return cells
	}

	return slices.Insert(cells, i, c)
}

func findCell(cells []cell, key []byte) (i int, found bool) {
	return slices.BinarySearchFunc(cells, key, func(existing cell, target []byte) int {
		return bytes.Compare(existing.key, target)
	})
}

func decodeValue(body []byte) (value []byte, ref valuelog.Ref, err error) {
	if len(body) < valueFlagSize {
		return nil, ref, errInvalidNode
	}

	var flag = body[0]
	body = body[valueFlagSize:]
	switch {
	case flag == externalFlag && len(body) == valueRefSize:
		ref.Offset = binary.LittleEndian.Uint64(body[:8])
		ref.Length = binary.LittleEndian.Uint32(body[8:])
		if ref.Length <= valuelog.InlineLimit {
			return nil, valuelog.Ref{}, errInvalidNode
		}
		return nil, ref, nil
	case flag <= valuelog.InlineLimit && int(flag) == len(body):
		return body, ref, nil
	default:
		return nil, ref, errInvalidNode
	}
}

func decodeChild(body []byte) (offset uint64, err error) {
	if len(body) != childSize {
		return 0, errInvalidNode
	}

	offset = binary.LittleEndian.Uint64(body)
	if !disk.ValidOffset(offset) {
		return 0, errInvalidNode
	}

	return offset, nil
}
