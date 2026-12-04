package tree

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/valuelog"
)

const (
	nodeHeaderSize = 8
	slotSize       = 6
	hintSize       = 4
	nodeCapacity   = disk.PageSize - nodeHeaderSize
	maxNodeSlots   = nodeCapacity / slotSize
	maxTreeDepth   = 128
)

var (
	errInvalidNode  = errors.New("invalid tree page")
	errNodeTooLarge = errors.New("tree page exceeds capacity")
)

type nodeType byte

const (
	nodeLeaf nodeType = iota + 1
	nodeBranch
)

func makeNode(p *disk.Page) (n Node, err error) {
	var (
		kind  = nodeType(p[0])
		count = int(binary.LittleEndian.Uint16(p[1:3]))
		free  = int(binary.LittleEndian.Uint16(p[3:5]))
	)

	if (kind != nodeLeaf && kind != nodeBranch) || free > disk.PageSize || free < nodeHeaderSize+count*slotSize || (count == 0 && (kind == nodeBranch || free != disk.PageSize)) {
		return n, errInvalidNode
	}

	n.data = p
	n.kind = kind
	n.count = count
	n.free = free
	return n, nil
}

// Node is a read-only view over a cached page. The header is checked on open,
// and the cells are checked on access so a search can skip unrelated data.
type Node struct {
	data  *disk.Page
	kind  nodeType
	count int
	free  int
}

// IsBranch reports whether the page contains child references.
func (n Node) IsBranch() (branch bool) {
	return n.kind == nodeBranch
}

// Count reports how many slots the node contains.
func (n Node) Count() (count int) {
	return n.count
}

func (n Node) get(key []byte) (entry Entry, found bool, err error) {
	var body []byte
	if _, entry.Key, body, found, err = n.searchParts(key); err != nil || !found {
		return Entry{}, false, err
	}

	if entry.Value, entry.Ref, err = decodeValue(body); err != nil {
		return Entry{}, false, err
	}

	return entry, true, nil
}

// search returns the lower bound of key, with found set for an exact match.
func (n Node) search(key []byte) (i int, found bool, err error) {
	i, _, _, found, err = n.searchParts(key)
	return i, found, err
}

func (n Node) searchParts(key []byte) (i int, matchKey, matchBody []byte, found bool, err error) {
	if uint(n.count) > maxNodeSlots {
		return 0, nil, nil, false, errInvalidNode
	}

	var (
		data = n.data
		hint = keyPrefix(key)
		lo   = 0
		hi   = n.count
	)

	for lo < hi {
		var (
			mid       = int(uint(lo+hi) >> 1)
			slot      = nodeHeaderSize + mid*slotSize
			candidate = binary.BigEndian.Uint32(data[slot : slot+hintSize])
		)

		switch {
		case candidate < hint:
			lo = mid + 1
		case candidate > hint:
			hi = mid
		default:
			var (
				start = int(binary.LittleEndian.Uint16(data[slot+hintSize : slot+slotSize]))
				end   = disk.PageSize
			)

			if mid > 0 {
				end = int(binary.LittleEndian.Uint16(data[slot-slotSize+hintSize : slot]))
			}

			var midKey, midBody []byte
			if midKey, midBody, err = n.partsWithBounds(mid, start, end); err != nil {
				return 0, nil, nil, false, err
			}

			switch bytes.Compare(midKey, key) {
			case -1:
				lo = mid + 1
			case 1:
				hi = mid
			default:
				return mid, midKey, midBody, true, nil
			}
		}
	}

	return lo, nil, nil, false, nil
}

// childIndex chooses the child with the greatest lower bound at or below key.
// A key below the first lower bound also routes to the first child.
func (n Node) childIndex(key []byte) (i int, err error) {
	if n.kind != nodeBranch {
		return 0, errInvalidNode
	}

	var found bool
	if i, found, err = n.search(key); err != nil {
		return 0, err
	}

	if !found && i > 0 {
		i--
	}

	return i, nil
}

// childFor locates and decodes the child offset for key in a branch node.
func (n Node) childFor(key []byte, parent uint64) (offset uint64, err error) {
	if n.kind != nodeBranch {
		return 0, errInvalidNode
	}

	var (
		i     int
		body  []byte
		found bool
	)

	if i, _, body, found, err = n.searchParts(key); err != nil {
		return 0, err
	}

	if !found {
		if i > 0 {
			i--
		}

		if _, body, err = n.parts(i); err != nil {
			return 0, err
		}
	}

	// Recycled parents may sit below their children, so reject self-cycles and rely
	// on maxTreeDepth during traversal to stop deeper loops.
	if offset, err = decodeChild(body); err != nil || offset == parent {
		return 0, errInvalidNode
	}

	return offset, nil
}

// Child returns the child at slot i and rejects invalid or self-referential offsets.
func (n Node) Child(i int, parent uint64) (offset uint64, err error) {
	if n.kind != nodeBranch {
		return 0, errInvalidNode
	}

	var body []byte
	if _, body, err = n.parts(i); err != nil {
		return 0, err
	}

	// Recycled parents may sit below their children, so reject self-cycles and rely
	// on maxTreeDepth during traversal to stop deeper loops.
	if offset, err = decodeChild(body); err != nil || offset == parent {
		return 0, errInvalidNode
	}

	return offset, nil
}

// entry decodes a leaf slot directly for tree reads.
func (n Node) entry(i int) (entry Entry, err error) {
	var body []byte
	if entry.Key, body, err = n.parts(i); err != nil {
		return Entry{}, err
	}
	if entry.Value, entry.Ref, err = decodeValue(body); err != nil {
		return Entry{}, err
	}

	return entry, nil
}

// entryWithEnd decodes leaf slot i using the caller-provided cell end offset.
func (n Node) entryWithEnd(i, end int) (entry Entry, start int, err error) {
	if uint(i) >= uint(n.count) || uint(n.count) > maxNodeSlots {
		return Entry{}, 0, errInvalidNode
	}

	start = n.cellOffset(i)
	if uint(start) > disk.PageSize-keyLengthSize || uint(end) > disk.PageSize || start < n.free || (i == n.count-1 && start != n.free) {
		return Entry{}, 0, errInvalidNode
	}

	var keyStart = start + keyLengthSize
	if keyStart > end {
		return Entry{}, 0, errInvalidNode
	}

	var (
		data      = n.data[:]
		keyLength = int(binary.LittleEndian.Uint16(data[start:keyStart]))
		cell      = data[keyStart:end:end]
	)

	if keyLength > MaxKeySize || keyLength > len(cell) {
		return Entry{}, 0, errInvalidNode
	}

	entry.Key = cell[:keyLength:keyLength]
	if entry.Value, entry.Ref, err = decodeValue(cell[keyLength:]); err != nil {
		return Entry{}, 0, err
	}

	return entry, start, nil
}

// decodeCells decodes all slots in a single forward pass with cached cell bounds.
func (n Node) decodeCells(dst []cell, parent uint64) (err error) {
	if len(dst) != n.count || uint(n.count) > maxNodeSlots {
		return errInvalidNode
	}

	switch n.kind {
	case nodeBranch:
		return n.decodeBranchCells(dst, parent)
	default:
		return n.decodeLeafCells(dst)
	}
}

func (n Node) decodeLeafCells(dst []cell) (err error) {
	var (
		data = n.data[:]
		end  = disk.PageSize
		free = n.free
		last = len(dst) - 1
		dir  = data[nodeHeaderSize : nodeHeaderSize+len(dst)*slotSize]
	)

	for i := range dst {
		if len(dir) < slotSize {
			return errInvalidNode
		}

		var start = int(binary.LittleEndian.Uint16(dir[hintSize:slotSize]))
		dir = dir[slotSize:]
		if uint(start) > disk.PageSize-keyLengthSize || uint(end) > disk.PageSize || start < free || (i == last && start != free) {
			return errInvalidNode
		}

		var keyStart = start + keyLengthSize
		if keyStart > end {
			return errInvalidNode
		}

		var (
			keyLength = int(binary.LittleEndian.Uint16(data[start:keyStart]))
			raw       = data[keyStart:end:end]
		)

		if keyLength > MaxKeySize || keyLength > len(raw) {
			return errInvalidNode
		}

		var body = raw[keyLength:]
		if len(body) < valueFlagSize {
			return errInvalidNode
		}

		var (
			flag = body[0]
			rest = body[valueFlagSize:]
			c    = cell{key: raw[:keyLength:keyLength]}
		)

		switch {
		case flag <= valuelog.InlineLimit && int(flag) == len(rest):
			c.value = rest
		case flag == externalFlag && len(rest) == valueRefSize:
			c.ref.Offset = binary.LittleEndian.Uint64(rest[:8])
			c.ref.Length = binary.LittleEndian.Uint32(rest[8:])
			if c.ref.Length <= valuelog.InlineLimit {
				return errInvalidNode
			}
		default:
			return errInvalidNode
		}

		dst[i] = c
		end = start
	}

	return nil
}

func (n Node) decodeBranchCells(dst []cell, parent uint64) (err error) {
	var (
		data = n.data[:]
		end  = disk.PageSize
		free = n.free
		last = len(dst) - 1
		dir  = data[nodeHeaderSize : nodeHeaderSize+len(dst)*slotSize]
	)

	for i := range dst {
		if len(dir) < slotSize {
			return errInvalidNode
		}

		var start = int(binary.LittleEndian.Uint16(dir[hintSize:slotSize]))
		dir = dir[slotSize:]
		if uint(start) > disk.PageSize-keyLengthSize || uint(end) > disk.PageSize || start < free || (i == last && start != free) {
			return errInvalidNode
		}

		var keyStart = start + keyLengthSize
		if keyStart > end {
			return errInvalidNode
		}

		var (
			keyLength = int(binary.LittleEndian.Uint16(data[start:keyStart]))
			raw       = data[keyStart:end:end]
		)

		if keyLength > MaxKeySize || keyLength > len(raw) {
			return errInvalidNode
		}

		var body = raw[keyLength:]
		if len(body) != childSize {
			return errInvalidNode
		}

		var child = binary.LittleEndian.Uint64(body)
		if !disk.ValidOffset(child) || child == parent {
			return errInvalidNode
		}

		dst[i] = cell{key: raw[:keyLength:keyLength], child: child}
		end = start
	}

	return nil
}

// cell returns key and value slices that alias immutable page data.
func (n Node) cell(i int) (c cell, err error) {
	var body []byte
	if c.key, body, err = n.parts(i); err != nil {
		return c, err
	}

	if err = c.decode(n.kind, body); err != nil {
		return cell{}, err
	}

	return c, nil
}

func (n Node) parts(i int) (key, body []byte, err error) {
	if uint(i) >= uint(n.count) || uint(n.count) > maxNodeSlots {
		return nil, nil, errInvalidNode
	}

	var (
		start = n.cellOffset(i)
		end   = disk.PageSize
	)

	if i > 0 {
		end = n.cellOffset(i - 1)
	}

	return n.partsWithBounds(i, start, end)
}

func (n Node) partsWithBounds(i, start, end int) (key, body []byte, err error) {
	if uint(start) > disk.PageSize-keyLengthSize || uint(end) > disk.PageSize || start < n.free || (i == n.count-1 && start != n.free) {
		return nil, nil, errInvalidNode
	}

	var keyStart = start + keyLengthSize
	if keyStart > end {
		return nil, nil, errInvalidNode
	}

	var (
		data      = n.data[:]
		keyLength = int(binary.LittleEndian.Uint16(data[start:keyStart]))
		cell      = data[keyStart:end:end]
	)

	if keyLength > MaxKeySize || keyLength > len(cell) {
		return nil, nil, errInvalidNode
	}

	return cell[:keyLength:keyLength], cell[keyLength:], nil
}

func (n Node) cellOffset(i int) (offset int) {
	if uint(i) >= maxNodeSlots {
		return 0
	}

	var at = uint(nodeHeaderSize+hintSize) + uint(i)*slotSize
	return int(binary.LittleEndian.Uint16(n.data[at : at+2]))
}
