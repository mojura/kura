package valuelog

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"os"
)

const streamKeyStackSize = 256

func newStreamWriter(log *Log, key []byte) (sw *StreamWriter, err error) {
	if len(key) > math.MaxUint16 {
		return nil, ErrInvalidRecord
	}

	var (
		offset    = log.Size()
		prefixLen = HeaderSize + uint64(len(key))
	)

	if offset > math.MaxInt64 || prefixLen > math.MaxInt64-offset {
		return nil, ErrInvalidRecord
	}

	var (
		stackBuf [HeaderSize + streamKeyStackSize]byte
		prefix   []byte
	)

	switch len(key) <= streamKeyStackSize {
	case true:
		prefix = stackBuf[:prefixLen]
	default:
		prefix = make([]byte, prefixLen)
	}

	copy(prefix[HeaderSize:], key)
	if _, err = log.file.WriteAt(prefix, int64(offset)); err != nil {
		var truncErr error
		if truncErr = log.file.Truncate(int64(offset)); truncErr != nil {
			truncErr = fmt.Errorf("truncate failed stream at offset %d: %w", offset, truncErr)
		}

		return nil, errors.Join(fmt.Errorf("begin value stream at offset %d: %w", offset, err), truncErr)
	}

	sw = &StreamWriter{
		log:     log,
		offset:  offset,
		pos:     offset + prefixLen,
		keyLen:  uint16(len(key)),
		bodyCRC: crc32.Update(0, castagnoliTable, key),
	}
	return sw, nil
}

// StreamWriter appends a single large value record incrementally to a Log
// without buffering the full payload in memory. It is restricted to the log's
// single writer.
type StreamWriter struct {
	log     *Log
	offset  uint64
	pos     uint64
	valLen  uint64
	keyLen  uint16
	bodyCRC uint32
	closed  bool
}

// Write appends p to the value payload and updates the running CRC32C.
func (sw *StreamWriter) Write(p []byte) (n int, err error) {
	if sw.closed {
		return 0, os.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}

	var (
		chunkLen   = uint64(len(p))
		nextValLen = sw.valLen + chunkLen
		recordSize = HeaderSize + uint64(sw.keyLen) + nextValLen
	)

	if nextValLen > math.MaxUint32 || recordSize > math.MaxInt || chunkLen > math.MaxInt64-sw.pos {
		return 0, ErrInvalidRecord
	}

	if n, err = sw.log.file.WriteAt(p, int64(sw.pos)); err != nil {
		return n, fmt.Errorf("write value stream at offset %d: %w", sw.pos, err)
	}

	sw.pos += uint64(n)
	sw.valLen += uint64(n)
	sw.bodyCRC = crc32.Update(sw.bodyCRC, castagnoliTable, p[:n])
	return n, nil
}

// Commit finalizes the record header with the combined CRC32C, advances the
// log's committed extent, and returns the record reference.
func (sw *StreamWriter) Commit() (ref Ref, err error) {
	if sw.closed {
		return ref, os.ErrClosed
	}
	if sw.valLen <= InlineLimit {
		return ref, ErrInvalidRecord
	}

	var header [HeaderSize]byte
	binary.LittleEndian.PutUint16(header[4:6], sw.keyLen)
	binary.LittleEndian.PutUint32(header[6:HeaderSize], uint32(sw.valLen))

	var (
		headerCRC = crc32.Checksum(header[4:HeaderSize], castagnoliTable)
		bodyLen   = int64(sw.keyLen) + int64(sw.valLen)
		totalCRC  = crc32Combine(headerCRC, sw.bodyCRC, bodyLen)
	)

	binary.LittleEndian.PutUint32(header[:4], totalCRC)
	if _, err = sw.log.file.WriteAt(header[:], int64(sw.offset)); err != nil {
		return ref, fmt.Errorf("commit value stream header at offset %d: %w", sw.offset, err)
	}

	sw.closed = true
	sw.log.size.Store(sw.pos)
	if sw.pos >= sw.log.nextMapSize.Load() {
		sw.log.mapSegments(sw.pos)
	}

	return Ref{Offset: sw.offset, Length: uint32(sw.valLen)}, nil
}

// Abort discards uncommitted bytes by truncating the log file back to the
// stream's starting offset without modifying the log's committed size.
func (sw *StreamWriter) Abort() (err error) {
	if sw.closed {
		return nil
	}

	sw.closed = true
	if err = sw.log.file.Truncate(int64(sw.offset)); err != nil {
		return fmt.Errorf("abort value stream at offset %d: %w", sw.offset, err)
	}

	return nil
}
