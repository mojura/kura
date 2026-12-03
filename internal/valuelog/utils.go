package valuelog

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"os"
	"syscall"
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

func mapFileSegment(file *os.File, offset int64, length int) (data []byte, err error) {
	var raw syscall.RawConn
	if raw, err = file.SyscallConn(); err != nil {
		return nil, fmt.Errorf("acquire value log descriptor: %w", err)
	}

	var mapErr error
	if err = raw.Control(func(fd uintptr) {
		data, mapErr = syscall.Mmap(int(fd), offset, length, syscall.PROT_READ, syscall.MAP_SHARED)
	}); err != nil {
		return nil, fmt.Errorf("control value log descriptor: %w", err)
	}
	if mapErr != nil {
		return nil, fmt.Errorf("mmap value log segment at %d: %w", offset, mapErr)
	}

	return data, nil
}

func unmapSegments(segments segmentTable) (err error) {
	for i, seg := range segments {
		if unmapErr := syscall.Munmap(seg); unmapErr != nil {
			err = errors.Join(err, fmt.Errorf("unmap value log segment %d: %w", i, unmapErr))
		}
	}

	return err
}

func readMappedRecord(record, key []byte, length uint32, verifyChecksum bool) (value []byte, err error) {
	var header = record[:HeaderSize]
	if binary.LittleEndian.Uint16(header[4:6]) != uint16(len(key)) || binary.LittleEndian.Uint32(header[6:]) != length {
		return nil, ErrInvalidRecord
	}

	if verifyChecksum && crc32.Checksum(record[4:], castagnoliTable) != binary.LittleEndian.Uint32(header[:4]) {
		return nil, ErrInvalidRecord
	}

	var keyEnd = HeaderSize + len(key)
	if !bytes.Equal(key, record[HeaderSize:keyEnd]) {
		return nil, ErrInvalidRecord
	}

	value = make([]byte, length)
	copy(value, record[keyEnd:])
	return value, nil
}
