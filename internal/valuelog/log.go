package valuelog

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

const (
	// HeaderSize is the size of a record's CRC and length fields.
	HeaderSize = 10
	// InlineLimit is the largest value that belongs in a leaf cell.
	InlineLimit = 64

	maxSingleReadSize = 1 << 10
)

// ErrInvalidRecord indicates a malformed or out-of-bounds record.
var ErrInvalidRecord = errors.New("invalid value log record")

// NewLog opens a value log or creates one exclusively.
func NewLog(path string, create bool) (v *Log, err error) {
	v = &Log{}
	if v.file, err = os.OpenFile(path, openFlags(create), 0o600); err != nil {
		return nil, fmt.Errorf("open value log %q: %w", path, err)
	}

	if err = v.loadSize(); err != nil {
		return nil, errors.Join(err, v.Close())
	}

	return v, nil
}

// Log stores external values and supports concurrent reads of committed records.
type Log struct {
	file *os.File
	size atomic.Uint64
}

func (v *Log) loadSize() (err error) {
	var info os.FileInfo
	if info, err = v.file.Stat(); err != nil {
		return fmt.Errorf("stat value log: %w", err)
	}

	v.size.Store(uint64(info.Size()))
	return nil
}

// Size returns the current log extent in bytes.
func (v *Log) Size() (size uint64) {
	return v.size.Load()
}

// Append writes a checksum-protected record and returns its reference.
func (v *Log) Append(key, value []byte) (ref Ref, err error) {
	var offset = v.Size()
	var length = HeaderSize + uint64(len(key)) + uint64(len(value))
	if len(key) > math.MaxUint16 || len(value) <= InlineLimit || length > math.MaxInt || uint64(len(value)) > math.MaxUint32 || length > math.MaxInt64-offset {
		return ref, ErrInvalidRecord
	}

	var record = make([]byte, int(length))
	binary.LittleEndian.PutUint16(record[4:6], uint16(len(key)))
	binary.LittleEndian.PutUint32(record[6:HeaderSize], uint32(len(value)))
	copy(record[HeaderSize:], key)
	copy(record[HeaderSize+len(key):], value)
	binary.LittleEndian.PutUint32(record[:4], crc32.ChecksumIEEE(record[4:]))
	var n int
	n, err = v.file.WriteAt(record, int64(offset))
	// Preserve any bytes written before a partial write failed.
	v.size.Store(offset + uint64(n))
	if err != nil {
		return ref, fmt.Errorf("append value at offset %d: %w", offset, err)
	}

	return Ref{Offset: offset, Length: uint32(len(value))}, nil
}

// Read validates a record and returns a caller-owned value.
func (v *Log) Read(key []byte, ref Ref) (value []byte, err error) {
	var size = v.Size()
	var payloadSize = uint64(len(key)) + uint64(ref.Length)
	if len(key) > math.MaxUint16 || ref.Length <= InlineLimit || payloadSize > math.MaxInt || ref.Offset > size || HeaderSize+payloadSize > size-ref.Offset {
		return nil, ErrInvalidRecord
	}

	if HeaderSize+payloadSize <= maxSingleReadSize {
		return v.readSmallRecord(key, ref, int(payloadSize))
	}

	var header [HeaderSize]byte
	return v.readRecord(key, ref, int(payloadSize), header[:])
}

func (v *Log) readSmallRecord(key []byte, ref Ref, payloadSize int) (value []byte, err error) {
	// Keep the staged record on the stack so owned values retain the same allocation size.
	var record [maxSingleReadSize]byte
	return v.readRecord(key, ref, payloadSize, record[:HeaderSize+payloadSize])
}

// readRecord first reads either the header or the entire record into scratch.
func (v *Log) readRecord(key []byte, ref Ref, payloadSize int, scratch []byte) (value []byte, err error) {
	var n int
	n, err = v.file.ReadAt(scratch, int64(ref.Offset))
	if n < HeaderSize {
		return nil, fmt.Errorf("read value header at offset %d: %w", ref.Offset, err)
	}

	var header = scratch[:HeaderSize]
	if binary.LittleEndian.Uint16(header[4:6]) != uint16(len(key)) || binary.LittleEndian.Uint32(header[6:]) != ref.Length {
		return nil, ErrInvalidRecord
	}

	var payload = make([]byte, payloadSize)
	// Checksum the lengths in the payload buffer so scratch stays on the stack.
	var lengthBytes = copy(payload, header[4:])
	var checksum = crc32.ChecksumIEEE(payload[:lengthBytes])
	switch len(scratch) {
	case HeaderSize:
		_, err = v.file.ReadAt(payload, int64(ref.Offset)+HeaderSize)
	default:
		copy(payload, scratch[HeaderSize:])
	}
	if err != nil {
		return nil, fmt.Errorf("read value payload at offset %d: %w", ref.Offset, err)
	}

	checksum = crc32.Update(checksum, crc32.IEEETable, payload)
	if checksum != binary.LittleEndian.Uint32(header[:4]) || !bytes.Equal(key, payload[:len(key)]) {
		return nil, ErrInvalidRecord
	}

	return payload[len(key):], nil
}

// Sync makes appended records durable before the index publishes references.
func (v *Log) Sync() (err error) {
	if err = v.file.Sync(); err != nil {
		return fmt.Errorf("sync value log: %w", err)
	}

	return nil
}

// Close releases the log after its last reader finishes.
func (v *Log) Close() (err error) {
	if err = v.file.Close(); err != nil {
		return fmt.Errorf("close value log: %w", err)
	}

	return nil
}
