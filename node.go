package kura

import (
	"bytes"
	"encoding/binary"
	"errors"
)

const (
	nodeHeaderSize = 8
	slotSize       = 6
	hintSize       = 4
	nodeCapacity   = pageSize - nodeHeaderSize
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

func makeNode(p *page) (n node, err error) {
	var kind = nodeType(p[0])
	var count = int(binary.LittleEndian.Uint16(p[1:3]))
	var free = int(binary.LittleEndian.Uint16(p[3:5]))
	switch {
	case kind != nodeLeaf && kind != nodeBranch:
		return n, errInvalidNode
	case free > pageSize || free < nodeHeaderSize+count*slotSize:
		return n, errInvalidNode
	case count == 0 && (kind == nodeBranch || free != pageSize):
		return n, errInvalidNode
	default:
		return node{data: p, kind: kind, count: count, free: free}, nil
	}
}

// node is a read-only view over a cached page. The header is checked on open,
// and the cells are checked on access so a search can skip unrelated data.
type node struct {
	data  *page
	kind  nodeType
	count int
	free  int
}

// search returns the lower bound of key, with found set for an exact match.
func (n node) search(key []byte) (i int, found bool, err error) {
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
			midKey, _, readErr := n.parts(mid)
			if readErr != nil {
				return 0, false, readErr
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
func (n node) childIndex(key []byte) (i int, err error) {
	if n.kind != nodeBranch {
		return 0, errInvalidNode
	}

	i, found, err := n.search(key)
	if err != nil {
		return 0, err
	}

	if !found && i > 0 {
		i--
	}

	return i, nil
}

func (n node) child(i int, parent uint64) (offset uint64, err error) {
	c, err := n.cell(i)
	if err != nil {
		return 0, err
	}

	// Appending children before their parents prevents cycles in traversal.
	if c.child == 0 || c.child >= parent {
		return 0, errInvalidNode
	}

	return c.child, nil
}

// cell returns key and value slices that alias immutable page data.
func (n node) cell(i int) (c cell, err error) {
	key, body, err := n.parts(i)
	if err != nil {
		return c, err
	}

	c.key = key
	if err = c.decode(n.kind, body); err != nil {
		return cell{}, err
	}

	return c, nil
}

func (n node) parts(i int) (key, body []byte, err error) {
	if i < 0 || i >= n.count {
		return nil, nil, errInvalidNode
	}

	var start = n.cellOffset(i)
	var end = pageSize
	if i > 0 {
		end = n.cellOffset(i - 1)
	}

	if start < n.free || end > pageSize || end-start < keyLengthSize || (i == n.count-1 && start != n.free) {
		return nil, nil, errInvalidNode
	}

	var keyStart = start + keyLengthSize
	var keyLength = int(binary.LittleEndian.Uint16(n.data[start:keyStart]))
	var keyEnd = keyStart + keyLength
	if keyLength > maxKeySize || keyEnd > end {
		return nil, nil, errInvalidNode
	}

	return n.data[keyStart:keyEnd:keyEnd], n.data[keyEnd:end:end], nil
}

func (n node) cellOffset(i int) (offset int) {
	var at = nodeHeaderSize + i*slotSize + hintSize
	return int(binary.LittleEndian.Uint16(n.data[at : at+2]))
}
