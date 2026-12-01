package kura

import "encoding/binary"

const (
	keyLengthSize  = 2
	childSize      = 8
	valueFlagSize  = 1
	maxInlineValue = 64
	valueRefSize   = 12
	externalFlag   = 1 << 7
	// A cell can occupy at most half the payload, even with a full inline
	// value. This allows one insertion to be split into two pages.
	maxKeySize = nodeCapacity/2 - slotSize - keyLengthSize - valueFlagSize - maxInlineValue
)

type cell struct {
	key   []byte
	value []byte
	child uint64
	ref   valueRef
}

func (c cell) size(kind nodeType) (size int) {
	var keySize = slotSize + keyLengthSize + len(c.key)
	switch {
	case kind == nodeBranch:
		return keySize + childSize
	case c.ref.length != 0:
		return keySize + valueFlagSize + valueRefSize
	default:
		return keySize + valueFlagSize + len(c.value)
	}
}

func (c cell) valid(kind nodeType) (valid bool) {
	if len(c.key) > maxKeySize {
		return false
	}

	switch {
	case kind == nodeBranch:
		return validPageOffset(c.child) && len(c.value) == 0 && c.ref == (valueRef{})
	case c.ref.length != 0:
		return c.child == 0 && c.ref.length > maxInlineValue && len(c.value) == 0
	default:
		return c.child == 0 && c.ref.offset == 0 && len(c.value) <= maxInlineValue
	}
}

func (c cell) encode(kind nodeType, dst []byte) {
	binary.LittleEndian.PutUint16(dst, uint16(len(c.key)))
	copy(dst[keyLengthSize:], c.key)
	var body = dst[keyLengthSize+len(c.key):]
	switch {
	case kind == nodeBranch:
		binary.LittleEndian.PutUint64(body, c.child)
	case c.ref.length != 0:
		body[0] = externalFlag
		binary.LittleEndian.PutUint64(body[1:9], c.ref.offset)
		binary.LittleEndian.PutUint32(body[9:13], c.ref.length)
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
		if !validPageOffset(c.child) {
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
		c.ref.offset = binary.LittleEndian.Uint64(body[:8])
		c.ref.length = binary.LittleEndian.Uint32(body[8:])
		if c.ref.length <= maxInlineValue {
			return errInvalidNode
		}
	case flag <= maxInlineValue && int(flag) == len(body):
		c.value = body
	default:
		return errInvalidNode
	}

	return nil
}
