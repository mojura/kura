package tree

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/mojura/kura/internal/disk"
)

const (
	nodeHeaderSize = 8
	slotSize       = 6
	hintSize       = 4
	nodeCapacity   = disk.PageSize - nodeHeaderSize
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
	var kind = nodeType(p[0])
	var count = int(binary.LittleEndian.Uint16(p[1:3]))
	var free = int(binary.LittleEndian.Uint16(p[3:5]))
	switch {
	case kind != nodeLeaf && kind != nodeBranch:
		return n, errInvalidNode
	case free > disk.PageSize || free < nodeHeaderSize+count*slotSize:
		return n, errInvalidNode
	case count == 0 && (kind == nodeBranch || free != disk.PageSize):
		return n, errInvalidNode
	default:
		return Node{data: p, kind: kind, count: count, free: free}, nil
	}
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
	var i int
	if i, found, err = n.search(key); err != nil || !found {
		return entry, false, err
	}

	if entry, err = n.entry(i); err != nil {
		return entry, false, err
	}

	return entry, true, nil
}

// search returns the lower bound of key, with found set for an exact match.
func (n Node) search(key []byte) (i int, found bool, err error) {
	var hint = keyPrefix(key)
	var lo, hi = 0, n.count
	for lo < hi {
		var mid = lo + (hi-lo)/2
		var slot = nodeHeaderSize + mid*slotSize
		var candidate = binary.BigEndian.Uint32(n.data[slot : slot+hintSize])
		switch {
		case candidate < hint:
			lo = mid + 1
		case candidate > hint:
			hi = mid
		default:
			var midKey []byte
			if midKey, _, err = n.parts(mid); err != nil {
				return 0, false, err
			}

			switch bytes.Compare(midKey, key) {
			case -1:
				lo = mid + 1
			case 1:
				hi = mid
			default:
				return mid, true, nil
			}
		}
	}

	return lo, false, nil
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

// Child returns the child at slot i and rejects forward or cyclic references.
func (n Node) Child(i int, parent uint64) (offset uint64, err error) {
	if n.kind != nodeBranch {
		return 0, errInvalidNode
	}

	var body []byte
	if _, body, err = n.parts(i); err != nil {
		return 0, err
	}

	// Appending children before their parents prevents cycles in traversal.
	if offset, err = decodeChild(body); err != nil || offset >= parent {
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
	if i < 0 || i >= n.count {
		return nil, nil, errInvalidNode
	}

	var start = n.cellOffset(i)
	var end = disk.PageSize
	if i > 0 {
		end = n.cellOffset(i - 1)
	}

	if start < n.free || end > disk.PageSize || end-start < keyLengthSize || (i == n.count-1 && start != n.free) {
		return nil, nil, errInvalidNode
	}

	var keyStart = start + keyLengthSize
	var keyLength = int(binary.LittleEndian.Uint16(n.data[start:keyStart]))
	var keyEnd = keyStart + keyLength
	if keyLength > MaxKeySize || keyEnd > end {
		return nil, nil, errInvalidNode
	}

	return n.data[keyStart:keyEnd:keyEnd], n.data[keyEnd:end:end], nil
}

func (n Node) cellOffset(i int) (offset int) {
	var at = nodeHeaderSize + i*slotSize + hintSize
	return int(binary.LittleEndian.Uint16(n.data[at : at+2]))
}
