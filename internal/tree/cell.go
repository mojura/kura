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
	return slotSize + c.payloadSize(kind)
}

func (c cell) payloadSize(kind nodeType) (size int) {
	var keySize = keyLengthSize + len(c.key)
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
	var keyLen = len(c.key)
	if uint(keyLen) > MaxKeySize || len(dst) < keyLengthSize+keyLen {
		return
	}

	var keyEnd = keyLengthSize + keyLen
	binary.LittleEndian.PutUint16(dst[:keyLengthSize], uint16(keyLen))
	copy(dst[keyLengthSize:keyEnd], c.key)
	var body = dst[keyEnd:]
	switch {
	case kind == nodeBranch:
		if len(body) < childSize {
			return
		}

		binary.LittleEndian.PutUint64(body[:childSize], c.child)
	case c.ref.Length != 0:
		if len(body) < valueFlagSize+valueRefSize {
			return
		}

		body[0] = externalFlag
		binary.LittleEndian.PutUint64(body[1:9], c.ref.Offset)
		binary.LittleEndian.PutUint32(body[9:13], c.ref.Length)
	default:
		if len(body) < valueFlagSize {
			return
		}

		body[0] = byte(len(c.value))
		copy(body[valueFlagSize:], c.value)
	}
}

func (c *cell) decode(kind nodeType, body []byte) (err error) {
	if kind == nodeBranch {
		c.child, err = decodeChild(body)
		return err
	}

	c.value, c.ref, err = decodeValue(body)
	return err
}
