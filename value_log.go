package kura

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"os"
	"sync/atomic"
)

const valueHeaderSize = 10

var errInvalidValueRecord = errors.New("invalid value log record")

func newValueLog(path string, create bool) (v *valueLog, err error) {
	var flags = os.O_RDWR
	if create {
		flags |= os.O_CREATE | os.O_EXCL
	}

	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open value log %q: %w", path, err)
	}

	v = &valueLog{file: f}
	info, err := f.Stat()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("stat value log: %w", err), v.close())
	}

	v.size.Store(uint64(info.Size()))
	return v, nil
}

// The writer alone advances size. Readers use it to bound record allocations.
type valueLog struct {
	file *os.File
	size atomic.Uint64
}

func (v *valueLog) append(key, value []byte) (ref valueRef, err error) {
	var offset = v.size.Load()
	var length = valueHeaderSize + uint64(len(key)) + uint64(len(value))
	if len(key) > maxKeySize || len(value) <= maxInlineValue || length > math.MaxInt || uint64(len(value)) > math.MaxUint32 || length > math.MaxInt64-offset {
		return ref, errInvalidValueRecord
	}

	var record = make([]byte, int(length))
	binary.LittleEndian.PutUint16(record[4:6], uint16(len(key)))
	binary.LittleEndian.PutUint32(record[6:valueHeaderSize], uint32(len(value)))
	copy(record[valueHeaderSize:], key)
	copy(record[valueHeaderSize+len(key):], value)
	binary.LittleEndian.PutUint32(record[:4], crc32.ChecksumIEEE(record[4:]))
	n, err := v.file.WriteAt(record, int64(offset))
	v.size.Store(offset + uint64(n))
	if err != nil {
		return ref, fmt.Errorf("append value at offset %d: %w", offset, err)
	}

	return valueRef{offset: offset, length: uint32(len(value))}, nil
}

func (v *valueLog) read(key []byte, ref valueRef) (value []byte, err error) {
	var size = v.size.Load()
	var payloadSize = uint64(len(key)) + uint64(ref.length)
	if ref.length <= maxInlineValue || payloadSize > math.MaxInt || ref.offset > size || valueHeaderSize+payloadSize > size-ref.offset {
		return nil, errInvalidValueRecord
	}

	var header [valueHeaderSize]byte
	if _, err = v.file.ReadAt(header[:], int64(ref.offset)); err != nil {
		return nil, fmt.Errorf("read value header at offset %d: %w", ref.offset, err)
	}

	if binary.LittleEndian.Uint16(header[4:6]) != uint16(len(key)) || binary.LittleEndian.Uint32(header[6:]) != ref.length {
		return nil, errInvalidValueRecord
	}

	var payload = make([]byte, int(payloadSize))
	if _, err = v.file.ReadAt(payload, int64(ref.offset)+valueHeaderSize); err != nil {
		return nil, fmt.Errorf("read value payload at offset %d: %w", ref.offset, err)
	}

	var checksum = crc32.Update(crc32.ChecksumIEEE(header[4:]), crc32.IEEETable, payload)
	if checksum != binary.LittleEndian.Uint32(header[:4]) || !bytes.Equal(key, payload[:len(key)]) {
		return nil, errInvalidValueRecord
	}

	return payload[len(key):], nil
}

func (v *valueLog) sync() (err error) {
	if err = v.file.Sync(); err != nil {
		return fmt.Errorf("sync value log: %w", err)
	}

	return nil
}

func (v *valueLog) close() (err error) {
	if err = v.file.Close(); err != nil {
		return fmt.Errorf("close value log: %w", err)
	}

	return nil
}
