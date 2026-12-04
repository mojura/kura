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

func validateMappedRecord(record, key []byte, length uint32, verifyChecksum bool) (err error) {
	var header = record[:HeaderSize]
	if binary.LittleEndian.Uint16(header[4:6]) != uint16(len(key)) || binary.LittleEndian.Uint32(header[6:]) != length {
		return ErrInvalidRecord
	}

	if verifyChecksum && crc32.Checksum(record[4:], castagnoliTable) != binary.LittleEndian.Uint32(header[:4]) {
		return ErrInvalidRecord
	}

	if !bytes.Equal(key, record[HeaderSize:HeaderSize+len(key)]) {
		return ErrInvalidRecord
	}

	return nil
}

func readMappedRecord(record, key []byte, length uint32, verifyChecksum bool) (value []byte, err error) {
	if err = validateMappedRecord(record, key, length, verifyChecksum); err != nil {
		return nil, err
	}

	value = make([]byte, length)
	copy(value, record[HeaderSize+len(key):])
	return value, nil
}

func readMappedEntry(record, key []byte, length uint32, verifyChecksum bool) (outKey, value []byte, err error) {
	if err = validateMappedRecord(record, key, length, verifyChecksum); err != nil {
		return nil, nil, err
	}

	var payload = make([]byte, len(record)-HeaderSize)
	copy(payload, record[HeaderSize:])
	outKey, value = splitPayload(payload, len(key))
	return outKey, value, nil
}

func splitPayload(payload []byte, keyLen int) (key, value []byte) {
	if keyLen == 0 {
		return []byte{}, payload[:len(payload):len(payload)]
	}

	return payload[:keyLen:keyLen], payload[keyLen:len(payload):len(payload)]
}

func growScratch(scratch *[]byte, size int) (buf []byte) {
	if scratch == nil {
		return make([]byte, size)
	}
	if cap(*scratch) < size {
		*scratch = make([]byte, size)
	}

	return (*scratch)[:size]
}

// crc32Combine combines two CRC32C (Castagnoli) checksums where crc1 is the
// checksum of block 1 and crc2 is the checksum of block 2 of length len2.
func crc32Combine(crc1, crc2 uint32, len2 int64) (out uint32) {
	if len2 <= 0 {
		return crc1
	}

	var (
		even [32]uint32
		odd  [32]uint32
		row  uint32 = 1
	)

	odd[0] = crc32.Castagnoli
	for n := 1; n < 32; n++ {
		odd[n] = row
		row <<= 1
	}

	gf2MatrixSquare(&even, &odd)
	gf2MatrixSquare(&odd, &even)

	for len2 != 0 {
		gf2MatrixSquare(&even, &odd)
		if len2&1 != 0 {
			crc1 = gf2MatrixTimes(&even, crc1)
		}
		len2 >>= 1
		if len2 == 0 {
			break
		}

		gf2MatrixSquare(&odd, &even)
		if len2&1 != 0 {
			crc1 = gf2MatrixTimes(&odd, crc1)
		}
		len2 >>= 1
	}

	return crc1 ^ crc2
}

func gf2MatrixTimes(mat *[32]uint32, vec uint32) (sum uint32) {
	var idx int
	for vec != 0 {
		if vec&1 != 0 {
			sum ^= mat[idx]
		}
		vec >>= 1
		idx++
	}

	return sum
}

func gf2MatrixSquare(square, mat *[32]uint32) {
	for n := range 32 {
		square[n] = gf2MatrixTimes(mat, mat[n])
	}
}
