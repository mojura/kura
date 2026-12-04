package valuelog

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"sync"
	"sync/atomic"
)

const (
	// HeaderSize is the size of a record's CRC and length fields.
	HeaderSize = 10
	// InlineLimit is the largest value that belongs in a leaf cell.
	InlineLimit = 64

	maxSingleReadSize   = 1 << 10
	maxMappedRecordSize = 64 << 10
	segmentShift        = 22
	segmentSize         = 1 << segmentShift
	segmentMask         = segmentSize - 1
	tailBlockShift      = 16
	tailBlockSize       = 1 << tailBlockShift
	tailBlockMask       = tailBlockSize - 1
	tailBlockCount      = segmentSize / tailBlockSize
)

var (
	// ErrInvalidRecord indicates a malformed or out-of-bounds record.
	ErrInvalidRecord = errors.New("invalid value log record")
	// ErrInvalidSyncMode indicates an unrecognized SyncMode value.
	ErrInvalidSyncMode = errors.New("invalid sync mode")
)

// NewLog opens a value log or creates one exclusively using SyncFull.
func NewLog(path string, create bool) (out *Log, err error) {
	return NewLogWithSyncMode(path, create, SyncFull)
}

// NewLogWithSyncMode opens a value log or creates one exclusively using the
// specified sync mode.
func NewLogWithSyncMode(path string, create bool, mode SyncMode) (out *Log, err error) {
	if !mode.Valid() {
		return nil, ErrInvalidSyncMode
	}

	var v Log
	v.syncMode = mode
	v.nextMapSize.Store(segmentSize)
	if v.file, err = os.OpenFile(path, openFlags(create), 0o600); err != nil {
		return nil, fmt.Errorf("open value log %q: %w", path, err)
	}

	if err = v.loadSize(0); err != nil {
		return nil, errors.Join(err, v.Close())
	}

	if size := v.Size(); size >= v.nextMapSize.Load() {
		v.mapSegments(size)
	}

	return &v, nil
}

// Log stores external values and supports concurrent reads of committed records.
type Log struct {
	file        *os.File
	size        atomic.Uint64
	nextMapSize atomic.Uint64
	segments    atomic.Pointer[segmentTable]
	tailBlocks  [tailBlockCount]atomic.Pointer[tailBlock]
	mapMu       sync.Mutex
	mapDisabled bool
	closed      atomic.Bool
	syncMode    SyncMode
	mapFn       func(offset int64, length int) ([]byte, error)
	syncFn      func() error
	writeFn     func(offset uint64, records []byte) (int, error)
}

// SetFaultHooks installs optional cold-path hooks for fault-injection tests.
func (v *Log) SetFaultHooks(writeFn func(offset uint64, records []byte) (int, error), syncFn func() error) {
	v.writeFn = writeFn
	v.syncFn = syncFn
}

func (v *Log) loadSize(known uint64) (err error) {
	var info os.FileInfo
	if info, err = v.file.Stat(); err != nil {
		return fmt.Errorf("stat value log: %w", err)
	}

	v.size.Store(max(known, uint64(info.Size())))
	return nil
}

// Size returns the current log extent in bytes.
func (v *Log) Size() (size uint64) {
	return v.size.Load()
}

// Append writes a checksum-protected record and returns its reference.
func (v *Log) Append(key, value []byte) (ref Ref, err error) {
	var offset = v.Size()
	var length int
	if length, err = recordLength(offset, key, value); err != nil {
		return ref, err
	}

	return v.appendRecord(offset, length, key, value)
}

// BeginStream starts a single-writer streaming append for key at the current
// log end. The log's committed extent is not advanced until Commit succeeds, so
// concurrent readers never observe uncommitted bytes. Call Commit or Abort to
// finish the stream.
func (v *Log) BeginStream(key []byte) (sw *StreamWriter, err error) {
	return newStreamWriter(v, key)
}

func (v *Log) appendRecord(offset uint64, length int, key, value []byte) (ref Ref, err error) {
	var record = make([]byte, length)
	encodeRecord(record, key, value)
	if err = v.writeRecords(offset, record); err != nil {
		return ref, err
	}

	return Ref{Offset: offset, Length: uint32(len(value))}, nil
}

func (v *Log) writeRecords(offset uint64, records []byte) (err error) {
	var n int
	switch {
	case v.writeFn != nil:
		n, err = v.writeFn(offset, records)
	default:
		n, err = v.file.WriteAt(records, int64(offset))
	}
	// Preserve any bytes written before a partial write failed.
	var known = offset + uint64(n)
	v.size.Store(known)
	if err != nil {
		// A failed WriteAt can extend the file without reporting every byte.
		return errors.Join(fmt.Errorf("append value at offset %d: %w", offset, err), v.loadSize(known))
	}

	if known >= v.nextMapSize.Load() {
		v.mapSegments(known)
	}

	return nil
}

func (v *Log) mapSegments(target uint64) {
	v.mapMu.Lock()
	defer v.mapMu.Unlock()

	if v.closed.Load() || v.mapDisabled {
		return
	}

	var shifted = target >> segmentShift
	if shifted > uint64(math.MaxInt) {
		shifted = uint64(math.MaxInt)
	}

	var (
		targetCount = int(shifted)
		cur         = v.segments.Load()
		curCount    int
	)

	if cur != nil {
		curCount = len(*cur)
	}
	if targetCount <= curCount {
		v.updateNextMapSize(curCount)
		return
	}

	var next = make(segmentTable, curCount, targetCount)
	if cur != nil {
		copy(next, *cur)
	}

	for i := curCount; i < targetCount; i++ {
		var seg []byte
		var err error
		if seg, err = v.mapSegment(int64(i)*segmentSize, segmentSize); err != nil {
			v.mapDisabled = true
			v.nextMapSize.Store(math.MaxUint64)
			break
		}

		next = append(next, seg)
	}

	if len(next) > curCount {
		v.segments.Store(&next)
		v.clearTailBlocks(len(next))
	}
	if !v.mapDisabled {
		v.updateNextMapSize(len(next))
	}
}

func (v *Log) clearTailBlocks(mappedCount int) {
	var limit = uint64(mappedCount)
	for i := range v.tailBlocks {
		for {
			var blk = v.tailBlocks[i].Load()
			if blk == nil || blk.segIdx >= limit {
				break
			}
			if v.tailBlocks[i].CompareAndSwap(blk, nil) {
				break
			}
		}
	}
}

func (v *Log) mapSegment(offset int64, length int) (data []byte, err error) {
	if v.mapFn != nil {
		return v.mapFn(offset, length)
	}

	return mapFileSegment(v.file, offset, length)
}

func (v *Log) updateNextMapSize(mappedCount int) {
	var next = uint64(mappedCount) + 1
	if next > math.MaxUint64>>segmentShift {
		v.nextMapSize.Store(math.MaxUint64)
		return
	}

	v.nextMapSize.Store(next << segmentShift)
}

// Read validates a record's bounds, header lengths, and key association and
// returns a caller-owned value. When verifyChecksum is true, it also verifies
// the record's CRC32C checksum.
func (v *Log) Read(key []byte, ref Ref, verifyChecksum bool) (value []byte, err error) {
	var (
		payloadSize uint64
		recordSize  uint64
	)

	if payloadSize, recordSize, err = v.validateReadBounds(key, ref); err != nil {
		return nil, err
	}

	if record, ok := v.mappedRecord(ref.Offset, recordSize); ok {
		return readMappedRecord(record, key, ref.Length, verifyChecksum)
	}
	if record, ok := v.tailRecord(ref.Offset, recordSize); ok {
		return readMappedRecord(record, key, ref.Length, verifyChecksum)
	}

	var payload []byte
	if payload, err = v.readPayload(key, ref, int(payloadSize), verifyChecksum); err != nil {
		return nil, err
	}

	return payload[len(key):], nil
}

// ReadEntry validates a record's bounds, header lengths, and key association
// and returns caller-owned copies of both key and value backed by a single
// allocation. When verifyChecksum is true, it also verifies the record's
// CRC32C checksum.
func (v *Log) ReadEntry(key []byte, ref Ref, verifyChecksum bool) (outKey, value []byte, err error) {
	var (
		payloadSize uint64
		recordSize  uint64
	)

	if payloadSize, recordSize, err = v.validateReadBounds(key, ref); err != nil {
		return nil, nil, err
	}

	if record, ok := v.mappedRecord(ref.Offset, recordSize); ok {
		return readMappedEntry(record, key, ref.Length, verifyChecksum)
	}
	if record, ok := v.tailRecord(ref.Offset, recordSize); ok {
		return readMappedEntry(record, key, ref.Length, verifyChecksum)
	}

	var payload []byte
	if payload, err = v.readPayload(key, ref, int(payloadSize), verifyChecksum); err != nil {
		return nil, nil, err
	}

	outKey, value = splitPayload(payload, len(key))
	return outKey, value, nil
}

// ReadMappedView validates a mapped record's bounds, header lengths, and key
// association and returns a direct read-only view into the mapped segment.
// It reports ok=false when the record is not covered by a mapped segment.
func (v *Log) ReadMappedView(key []byte, ref Ref, verifyChecksum bool) (value []byte, ok bool, err error) {
	var recordSize uint64
	if _, recordSize, err = v.validateReadBounds(key, ref); err != nil {
		return nil, false, err
	}

	var record []byte
	if record, ok = v.mappedRecord(ref.Offset, recordSize); !ok {
		return nil, false, nil
	}

	if err = validateMappedRecord(record, key, ref.Length, verifyChecksum); err != nil {
		return nil, false, err
	}

	return record[HeaderSize+len(key) : len(record) : len(record)], true, nil
}

// ReadDirectView validates a record's bounds, header lengths, and key
// association and returns a direct read-only view into a mapped segment or
// cached tail block. It reports ok=false when no direct view is available.
func (v *Log) ReadDirectView(key []byte, ref Ref, verifyChecksum bool) (value []byte, ok bool, err error) {
	var recordSize uint64
	if _, recordSize, err = v.validateReadBounds(key, ref); err != nil {
		return nil, false, err
	}

	var record []byte
	if record, ok = v.mappedRecord(ref.Offset, recordSize); !ok {
		if record, ok = v.tailRecord(ref.Offset, recordSize); !ok {
			return nil, false, nil
		}
	}

	if err = validateMappedRecord(record, key, ref.Length, verifyChecksum); err != nil {
		return nil, false, err
	}

	return record[HeaderSize+len(key) : len(record) : len(record)], true, nil
}

// ReadView validates a record's bounds, header lengths, and key association
// and returns a read-only view of the value. For mapped or cached tail-block
// records, the slice aliases the backing buffer with zero allocations. For
// uncached or cross-block records, it reads into scratch (growing it as needed).
func (v *Log) ReadView(key []byte, ref Ref, scratch *[]byte, verifyChecksum bool) (value []byte, err error) {
	var (
		payloadSize uint64
		recordSize  uint64
	)

	if payloadSize, recordSize, err = v.validateReadBounds(key, ref); err != nil {
		return nil, err
	}

	if record, ok := v.mappedRecord(ref.Offset, recordSize); ok {
		if err = validateMappedRecord(record, key, ref.Length, verifyChecksum); err != nil {
			return nil, err
		}

		return record[HeaderSize+len(key) : len(record) : len(record)], nil
	}
	if record, ok := v.tailRecord(ref.Offset, recordSize); ok {
		if err = validateMappedRecord(record, key, ref.Length, verifyChecksum); err != nil {
			return nil, err
		}

		return record[HeaderSize+len(key) : len(record) : len(record)], nil
	}

	var payload []byte
	if payload, err = v.readPayloadInto(key, ref, int(payloadSize), scratch, verifyChecksum); err != nil {
		return nil, err
	}

	return payload[len(key):len(payload):len(payload)], nil
}

// OpenValueSection validates a record and returns either a direct mapped slice
// or an io.SectionReader over the value payload region of the log file.
func (v *Log) OpenValueSection(key []byte, ref Ref, verifyChecksum bool) (mapped []byte, section *io.SectionReader, err error) {
	var recordSize uint64
	if _, recordSize, err = v.validateReadBounds(key, ref); err != nil {
		return nil, nil, err
	}

	if record, ok := v.mappedRecord(ref.Offset, recordSize); ok {
		if err = validateMappedRecord(record, key, ref.Length, verifyChecksum); err != nil {
			return nil, nil, err
		}

		return record[HeaderSize+len(key) : len(record) : len(record)], nil, nil
	}

	var (
		header [HeaderSize]byte
		n      int
	)

	n, err = v.file.ReadAt(header[:], int64(ref.Offset))
	if n < HeaderSize {
		return nil, nil, fmt.Errorf("read value header at offset %d: %w", ref.Offset, err)
	}
	if binary.LittleEndian.Uint16(header[4:6]) != uint16(len(key)) || binary.LittleEndian.Uint32(header[6:]) != ref.Length {
		return nil, nil, ErrInvalidRecord
	}

	var (
		keyStack [2048]byte
		keyBuf   []byte
	)

	switch {
	case len(key) <= len(keyStack):
		keyBuf = keyStack[:len(key)]
	default:
		keyBuf = make([]byte, len(key))
	}

	if len(keyBuf) > 0 {
		if _, err = v.file.ReadAt(keyBuf, int64(ref.Offset)+HeaderSize); err != nil {
			return nil, nil, fmt.Errorf("read value payload at offset %d: %w", ref.Offset, err)
		}
		if !bytes.Equal(key, keyBuf) {
			return nil, nil, ErrInvalidRecord
		}
	}

	var valueOffset = int64(ref.Offset) + HeaderSize + int64(len(key))
	if verifyChecksum {
		if err = v.verifySectionChecksum(header[:], keyBuf, ref.Offset, valueOffset, int64(ref.Length)); err != nil {
			return nil, nil, err
		}
	}

	return nil, io.NewSectionReader(v.file, valueOffset, int64(ref.Length)), nil
}

func (v *Log) validateReadBounds(key []byte, ref Ref) (payloadSize, recordSize uint64, err error) {
	var size = v.Size()
	payloadSize = uint64(len(key)) + uint64(ref.Length)
	recordSize = HeaderSize + payloadSize
	if len(key) > math.MaxUint16 || ref.Length <= InlineLimit || recordSize > math.MaxInt || ref.Offset > size || recordSize > size-ref.Offset {
		return 0, 0, ErrInvalidRecord
	}

	return payloadSize, recordSize, nil
}

func (v *Log) mappedRecord(offset, recordSize uint64) (record []byte, ok bool) {
	if recordSize > maxMappedRecordSize {
		return nil, false
	}

	var table = v.segments.Load()
	if table == nil {
		return nil, false
	}

	var segIdx = offset >> segmentShift
	if segIdx >= uint64(len(*table)) {
		return nil, false
	}

	var segOff = offset & segmentMask
	if recordSize > segmentSize-segOff {
		return nil, false
	}

	return (*table)[segIdx][segOff : segOff+recordSize], true
}

func (v *Log) mappedCount() (count uint64) {
	if table := v.segments.Load(); table != nil {
		return uint64(len(*table))
	}

	return 0
}

func (v *Log) tailRecord(offset, recordSize uint64) (record []byte, ok bool) {
	if recordSize > tailBlockSize {
		return nil, false
	}

	var segIdx = offset >> segmentShift
	if segIdx != v.mappedCount() {
		return nil, false
	}

	var (
		segOff   = offset & segmentMask
		blockIdx = segOff >> tailBlockShift
		blockOff = segOff & tailBlockMask
	)

	if recordSize > tailBlockSize-blockOff {
		return nil, false
	}

	var needed = blockOff + recordSize
	if blk := v.tailBlocks[blockIdx].Load(); blk != nil && blk.segIdx == segIdx && uint64(len(blk.data)) >= needed {
		return blk.data[blockOff:needed], true
	}

	return v.loadTailBlock(segIdx, blockIdx, blockOff, needed)
}

func (v *Log) loadTailBlock(segIdx, blockIdx, blockOff, needed uint64) (record []byte, ok bool) {
	var (
		blockStart = (segIdx << segmentShift) | (blockIdx << tailBlockShift)
		size       = v.Size()
	)

	if size <= blockStart || size-blockStart < needed {
		return nil, false
	}

	var wantLen = min(uint64(tailBlockSize), size-blockStart)
	var buf = make([]byte, wantLen)
	var n, err = v.file.ReadAt(buf, int64(blockStart))
	if err != nil || uint64(n) < needed {
		return nil, false
	}

	buf = buf[:n]
	if v.closed.Load() {
		return nil, false
	}
	if segIdx < v.mappedCount() {
		return buf[blockOff:needed], true
	}

	var next = &tailBlock{segIdx: segIdx, data: buf}
	for {
		var cur = v.tailBlocks[blockIdx].Load()
		if cur != nil && (cur.segIdx > segIdx || (cur.segIdx == segIdx && len(cur.data) >= len(buf))) {
			if cur.segIdx == segIdx {
				return cur.data[blockOff:needed], true
			}
			return buf[blockOff:needed], true
		}
		if v.tailBlocks[blockIdx].CompareAndSwap(cur, next) {
			return buf[blockOff:needed], true
		}
	}
}

func (v *Log) readPayload(key []byte, ref Ref, payloadSize int, verifyChecksum bool) (payload []byte, err error) {
	if HeaderSize+payloadSize <= maxSingleReadSize {
		return v.readSmallRecord(key, ref, payloadSize, verifyChecksum)
	}

	var header [HeaderSize]byte
	return v.readRecord(key, ref, payloadSize, header[:], verifyChecksum)
}

func (v *Log) readSmallRecord(key []byte, ref Ref, payloadSize int, verifyChecksum bool) (payload []byte, err error) {
	// Keep the staged record on the stack so owned values retain the same allocation size.
	var record [maxSingleReadSize]byte
	return v.readRecord(key, ref, payloadSize, record[:HeaderSize+payloadSize], verifyChecksum)
}

// readRecord first reads either the header or the entire record into scratch.
func (v *Log) readRecord(key []byte, ref Ref, payloadSize int, scratch []byte, verifyChecksum bool) (payload []byte, err error) {
	var n int
	n, err = v.file.ReadAt(scratch, int64(ref.Offset))
	if n < HeaderSize {
		return nil, fmt.Errorf("read value header at offset %d: %w", ref.Offset, err)
	}

	var header = scratch[:HeaderSize]
	if binary.LittleEndian.Uint16(header[4:6]) != uint16(len(key)) || binary.LittleEndian.Uint32(header[6:]) != ref.Length {
		return nil, ErrInvalidRecord
	}

	payload = make([]byte, payloadSize)
	var checksum uint32
	if verifyChecksum {
		// Checksum the lengths in the payload buffer so scratch stays on the stack.
		var lengthBytes = copy(payload, header[4:])
		checksum = crc32.Checksum(payload[:lengthBytes], castagnoliTable)
	}
	switch len(scratch) {
	case HeaderSize:
		_, err = v.file.ReadAt(payload, int64(ref.Offset)+HeaderSize)
	default:
		copy(payload, scratch[HeaderSize:])
	}
	if err != nil {
		return nil, fmt.Errorf("read value payload at offset %d: %w", ref.Offset, err)
	}

	if verifyChecksum {
		checksum = crc32.Update(checksum, castagnoliTable, payload)
		if checksum != binary.LittleEndian.Uint32(header[:4]) {
			return nil, ErrInvalidRecord
		}
	}
	if !bytes.Equal(key, payload[:len(key)]) {
		return nil, ErrInvalidRecord
	}

	return payload, nil
}

func (v *Log) readPayloadInto(key []byte, ref Ref, payloadSize int, scratch *[]byte, verifyChecksum bool) (payload []byte, err error) {
	var recordSize = HeaderSize + payloadSize
	if recordSize <= maxSingleReadSize {
		var (
			buf = growScratch(scratch, recordSize)
			n   int
		)

		n, err = v.file.ReadAt(buf, int64(ref.Offset))
		if n < HeaderSize {
			return nil, fmt.Errorf("read value header at offset %d: %w", ref.Offset, err)
		}

		var header = buf[:HeaderSize]
		if binary.LittleEndian.Uint16(header[4:6]) != uint16(len(key)) || binary.LittleEndian.Uint32(header[6:]) != ref.Length {
			return nil, ErrInvalidRecord
		}
		if err != nil {
			return nil, fmt.Errorf("read value payload at offset %d: %w", ref.Offset, err)
		}

		if verifyChecksum && crc32.Checksum(buf[4:], castagnoliTable) != binary.LittleEndian.Uint32(header[:4]) {
			return nil, ErrInvalidRecord
		}
		if !bytes.Equal(key, buf[HeaderSize:HeaderSize+len(key)]) {
			return nil, ErrInvalidRecord
		}

		return buf[HeaderSize:recordSize:recordSize], nil
	}

	var (
		header [HeaderSize]byte
		n      int
	)

	n, err = v.file.ReadAt(header[:], int64(ref.Offset))
	if n < HeaderSize {
		return nil, fmt.Errorf("read value header at offset %d: %w", ref.Offset, err)
	}
	if binary.LittleEndian.Uint16(header[4:6]) != uint16(len(key)) || binary.LittleEndian.Uint32(header[6:]) != ref.Length {
		return nil, ErrInvalidRecord
	}

	payload = growScratch(scratch, payloadSize)
	if _, err = v.file.ReadAt(payload, int64(ref.Offset)+HeaderSize); err != nil {
		return nil, fmt.Errorf("read value payload at offset %d: %w", ref.Offset, err)
	}

	if verifyChecksum {
		var checksum = crc32.Checksum(header[4:], castagnoliTable)
		checksum = crc32.Update(checksum, castagnoliTable, payload)
		if checksum != binary.LittleEndian.Uint32(header[:4]) {
			return nil, ErrInvalidRecord
		}
	}
	if !bytes.Equal(key, payload[:len(key)]) {
		return nil, ErrInvalidRecord
	}

	return payload[:payloadSize:payloadSize], nil
}

func (v *Log) verifySectionChecksum(header, key []byte, recordOffset uint64, valueOffset, valueLength int64) (err error) {
	var (
		checksum = crc32.Checksum(header[4:], castagnoliTable)
		buf      [32 << 10]byte
		pos      = valueOffset
		rem      = valueLength
	)

	checksum = crc32.Update(checksum, castagnoliTable, key)
	for rem > 0 {
		var chunk = int64(len(buf))
		if chunk > rem {
			chunk = rem
		}

		if _, err = v.file.ReadAt(buf[:chunk], pos); err != nil {
			return fmt.Errorf("read value payload at offset %d: %w", recordOffset, err)
		}

		checksum = crc32.Update(checksum, castagnoliTable, buf[:chunk])
		pos += chunk
		rem -= chunk
	}

	if checksum != binary.LittleEndian.Uint32(header[:4]) {
		return ErrInvalidRecord
	}

	return nil
}

// Sync makes appended records durable before the index publishes references.
func (v *Log) Sync() (err error) {
	if err = v.sync(); err != nil {
		return fmt.Errorf("sync value log: %w", err)
	}

	return nil
}

func (v *Log) sync() (err error) {
	if v.syncFn != nil {
		return v.syncFn()
	}

	return syncFile(v.file, v.syncMode)
}

// Close releases the log after its last reader finishes.
func (v *Log) Close() (err error) {
	v.mapMu.Lock()
	v.closed.Store(true)
	v.nextMapSize.Store(math.MaxUint64)
	var table = v.segments.Swap(nil)
	v.mapMu.Unlock()

	for i := range v.tailBlocks {
		v.tailBlocks[i].Store(nil)
	}

	if table != nil {
		err = unmapSegments(*table)
	}
	if closeErr := v.file.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("close value log: %w", closeErr))
	}

	return err
}
