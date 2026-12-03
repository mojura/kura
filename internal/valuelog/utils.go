package valuelog

import (
	"encoding/binary"
	"hash/crc32"
	"math"
	"os"
)

var castagnoliTable = crc32.MakeTable(crc32.Castagnoli)

func recordLength(offset uint64, key, value []byte) (length int, err error) {
	var size = HeaderSize + uint64(len(key)) + uint64(len(value))
	if len(key) > math.MaxUint16 || len(value) <= InlineLimit || size > math.MaxInt || uint64(len(value)) > math.MaxUint32 || offset > math.MaxInt64 || size > math.MaxInt64-offset {
		return 0, ErrInvalidRecord
	}

	return int(size), nil
}

func encodeRecord(record, key, value []byte) {
	binary.LittleEndian.PutUint16(record[4:6], uint16(len(key)))
	binary.LittleEndian.PutUint32(record[6:HeaderSize], uint32(len(value)))
	copy(record[HeaderSize:], key)
	copy(record[HeaderSize+len(key):], value)
	binary.LittleEndian.PutUint32(record[:4], crc32.Checksum(record[4:], castagnoliTable))
}

func openFlags(create bool) (flags int) {
	switch create {
	case true:
		return os.O_RDWR | os.O_CREATE | os.O_EXCL
	default:
		return os.O_RDWR
	}
}
