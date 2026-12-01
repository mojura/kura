package tree

import (
	"encoding/binary"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/valuelog"
)

const (
	keyLengthSize = 2
	childSize     = 8
	valueFlagSize = 1
	valueRefSize  = 12
	externalFlag  = 1 << 7
	// MaxKeySize limits a cell to half the payload, even with a full inline
	// value. This allows one insertion to be split into two pages.
	MaxKeySize = nodeCapacity/2 - slotSize - keyLengthSize - valueFlagSize - valuelog.InlineLimit
)

type cell struct {
	key   []byte
	value []byte
	child uint64
	ref   valuelog.Ref
}

func (c cell) size(kind nodeType) (size int) {
	var keySize = slotSize + keyLengthSize + len(c.key)
	switch {
	case kind == nodeBranch:
		return keySize + childSize
	case c.ref.Length != 0:
		return keySize + valueFlagSize + valueRefSize
	default:
		return keySize + valueFlagSize + len(c.value)
	}
}

func (c cell) valid(kind nodeType) (valid bool) {
	if len(c.key) > MaxKeySize {
		return false
	}

	switch {
	case kind == nodeBranch:
		return disk.ValidOffset(c.child) && len(c.value) == 0 && c.ref == (valuelog.Ref{})
	case c.ref.Length != 0:
		return c.child == 0 && c.ref.Length > valuelog.InlineLimit && len(c.value) == 0
	default:
		return c.child == 0 && c.ref.Offset == 0 && len(c.value) <= valuelog.InlineLimit
	}
}

func (c cell) encode(kind nodeType, dst []byte) {
	binary.LittleEndian.PutUint16(dst, uint16(len(c.key)))
	copy(dst[keyLengthSize:], c.key)
	var body = dst[keyLengthSize+len(c.key):]
	switch {
	case kind == nodeBranch:
		binary.LittleEndian.PutUint64(body, c.child)
	case c.ref.Length != 0:
		body[0] = externalFlag
		binary.LittleEndian.PutUint64(body[1:9], c.ref.Offset)
		binary.LittleEndian.PutUint32(body[9:13], c.ref.Length)
	default:
		body[0] = byte(len(c.value))
		copy(body[valueFlagSize:], c.value)
	}
}

func (c *cell) decode(kind nodeType, body []byte) (err error) {
	if kind == nodeBranch {
		if len(body) != childSize {
			return errInvalidNode
		}

		c.child = binary.LittleEndian.Uint64(body)
		if !disk.ValidOffset(c.child) {
			return errInvalidNode
		}

		return nil
	}

	if len(body) < valueFlagSize {
		return errInvalidNode
	}

	var flag = body[0]
	body = body[valueFlagSize:]
	switch {
	case flag == externalFlag && len(body) == valueRefSize:
		c.ref.Offset = binary.LittleEndian.Uint64(body[:8])
		c.ref.Length = binary.LittleEndian.Uint32(body[8:])
		if c.ref.Length <= valuelog.InlineLimit {
			return errInvalidNode
		}
	case flag <= valuelog.InlineLimit && int(flag) == len(body):
		c.value = body
	default:
		return errInvalidNode
	}

	return nil
}
