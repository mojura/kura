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
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func Test_Log_ReadWrite(t *testing.T) {
	var path = filepath.Join(t.TempDir(), "values.log")
	v, err := NewLog(path, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := v.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	var key = []byte("key")
	var value = bytes.Repeat([]byte{4}, 512)
	ref, err := v.Append(key, value)
	if err != nil || ref != (Ref{Length: 512}) {
		t.Fatalf("append returned %+v, %v", ref, err)
	}
	record, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(record) != HeaderSize+len(key)+len(value) ||
		binary.LittleEndian.Uint32(record[:4]) != crc32.Checksum(record[4:], castagnoliTable) ||
		binary.LittleEndian.Uint16(record[4:6]) != uint16(len(key)) ||
		binary.LittleEndian.Uint32(record[6:10]) != uint32(len(value)) ||
		!bytes.Equal(record[10:13], key) || !bytes.Equal(record[13:], value) {
		t.Fatalf("unexpected value log record of %d bytes", len(record))
	}
	got, err := v.Read(key, ref, true)
	if err != nil || !bytes.Equal(got, value) {
		t.Fatalf("read returned %d bytes and error %v", len(got), err)
	}
	if _, err = v.Read([]byte("bad"), ref, true); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("mismatched key returned %v", err)
	}
	if _, err = v.Read(key, Ref{Offset: 8, Length: ref.Length}, true); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("out-of-bounds reference returned %v", err)
	}
	if _, err = v.Read(key, Ref{Offset: ref.Offset, Length: ref.Length - 1}, true); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("mismatched header length returned %v", err)
	}
	if _, err = v.file.WriteAt([]byte{0xff}, HeaderSize+int64(len(key))); err != nil {
		t.Fatal(err)
	}

	corruptLog, err := NewLog(path, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := corruptLog.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	if _, err = corruptLog.Read(key, ref, true); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("bad CRC returned %v", err)
	}

	truncLog, err := NewLog(path, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := truncLog.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	if err = truncLog.file.Truncate(int64(truncLog.Size()) - 1); err != nil {
		t.Fatal(err)
	}
	if got, err = truncLog.Read(key, ref, true); got != nil || !errors.Is(err, io.EOF) {
		t.Fatalf("truncated payload returned %q, %v", got, err)
	}
}

func Test_Log_ReadChecksumPolicy(t *testing.T) {
	var sizes = []struct {
		name        string
		valueLength int
	}{
		{"bounded", 512},
		{"large", maxSingleReadSize + 1},
	}

	for _, size := range sizes {
		t.Run(size.name, func(t *testing.T) {
			var (
				path  = filepath.Join(t.TempDir(), "values.log")
				key   = []byte("key")
				value = bytes.Repeat([]byte{'v'}, size.valueLength)
			)

			v, err := NewLog(path, true)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if closeErr := v.Close(); closeErr != nil {
					t.Error(closeErr)
				}
			})

			var openReader = func() *Log {
				var r *Log
				if r, err = NewLog(path, false); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if closeErr := r.Close(); closeErr != nil {
						t.Error(closeErr)
					}
				})
				return r
			}

			ref, err := v.Append(key, value)
			if err != nil {
				t.Fatal(err)
			}

			// Corrupt value payload: detected when verifying, skipped when unverified.
			var valueOffset = int64(ref.Offset) + HeaderSize + int64(len(key))
			if _, err = v.file.WriteAt([]byte{'x'}, valueOffset); err != nil {
				t.Fatal(err)
			}

			var r = openReader()
			if _, err = r.Read(key, ref, true); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("verified read of corrupted value returned %v, want ErrInvalidRecord", err)
			}
			got, err := r.Read(key, ref, false)
			if err != nil || len(got) != len(value) || got[0] != 'x' {
				t.Fatalf("unverified read of corrupted value returned len=%d, err=%v", len(got), err)
			}

			// Restore value byte and write an IEEE CRC instead of CRC32C.
			if _, err = v.file.WriteAt(value[:1], valueOffset); err != nil {
				t.Fatal(err)
			}
			var raw = make([]byte, HeaderSize+len(key)+len(value))
			if _, err = v.file.ReadAt(raw, int64(ref.Offset)); err != nil {
				t.Fatal(err)
			}
			var ieee [4]byte
			binary.LittleEndian.PutUint32(ieee[:], crc32.ChecksumIEEE(raw[4:]))
			if _, err = v.file.WriteAt(ieee[:], int64(ref.Offset)); err != nil {
				t.Fatal(err)
			}

			r = openReader()
			if _, err = r.Read(key, ref, true); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("verified read of IEEE checksum returned %v, want ErrInvalidRecord", err)
			}
			if got, err = r.Read(key, ref, false); err != nil || !bytes.Equal(got, value) {
				t.Fatalf("unverified read with mismatched checksum returned len=%d, err=%v", len(got), err)
			}

			// Restore valid CRC32C, then corrupt key byte: both modes must reject.
			if _, err = v.file.WriteAt(raw[:4], int64(ref.Offset)); err != nil {
				t.Fatal(err)
			}
			var keyOffset = int64(ref.Offset) + HeaderSize
			if _, err = v.file.WriteAt([]byte{'z'}, keyOffset); err != nil {
				t.Fatal(err)
			}

			r = openReader()
			if _, err = r.Read(key, ref, false); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("unverified read of corrupted key returned %v, want ErrInvalidRecord", err)
			}
			if _, err = r.Read(key, ref, true); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("verified read of corrupted key returned %v, want ErrInvalidRecord", err)
			}

			// Restore key byte, then corrupt header length: both modes must reject.
			if _, err = v.file.WriteAt(key[:1], keyOffset); err != nil {
				t.Fatal(err)
			}
			if _, err = v.file.WriteAt([]byte{0xff}, int64(ref.Offset)+6); err != nil {
				t.Fatal(err)
			}

			r = openReader()
			if _, err = r.Read(key, ref, false); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("unverified read of corrupted header returned %v, want ErrInvalidRecord", err)
			}
			if _, err = r.Read(key, ref, true); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("verified read of corrupted header returned %v, want ErrInvalidRecord", err)
			}
		})
	}
}

func Test_Log_ReadRecordSizes(t *testing.T) {
	var tests = []struct {
		name        string
		key         []byte
		valueLength int
	}{
		{"empty value", []byte("key"), 0},
		{"inline limit", []byte("key"), InlineLimit},
		{"first external size with empty key", nil, InlineLimit + 1},
		{"one read limit", []byte("key"), maxSingleReadSize - HeaderSize - 3},
		{"above one read limit", []byte("key"), maxSingleReadSize - HeaderSize - 2},
		{"large value", []byte("key"), 65_536},
	}

	var v = openTestLog(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var value = bytes.Repeat([]byte{'v'}, tt.valueLength)
			ref, err := v.Append(tt.key, value)
			if len(value) <= InlineLimit {
				if !errors.Is(err, ErrInvalidRecord) {
					t.Fatalf("append inline length returned %v", err)
				}
				if _, err = v.Read(tt.key, Ref{Length: uint32(len(value))}, true); !errors.Is(err, ErrInvalidRecord) {
					t.Fatalf("read inline length as external returned %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}

			got, err := v.Read(tt.key, ref, true)
			if err != nil || !bytes.Equal(got, value) {
				t.Fatalf("read returned %d bytes and error %v", len(got), err)
			}
			got[0] ^= 1
			got, err = v.Read(tt.key, ref, true)
			if err != nil || !bytes.Equal(got, value) {
				t.Fatalf("read after caller mutation returned %d bytes and error %v", len(got), err)
			}
			if _, err = v.Read(tt.key, Ref{Offset: ref.Offset, Length: math.MaxUint32}, true); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("read oversized reference returned %v", err)
			}
		})
	}
}

func Test_Log_ReadWrongRecord(t *testing.T) {
	var v = openTestLog(t)
	var value = bytes.Repeat([]byte{'v'}, 512)
	first, err := v.Append([]byte("one"), value)
	if err != nil {
		t.Fatal(err)
	}
	second, err := v.Append([]byte("two"), value)
	if err != nil {
		t.Fatal(err)
	}

	first.Offset = second.Offset
	if got, readErr := v.Read([]byte("one"), first, true); got != nil || !errors.Is(readErr, ErrInvalidRecord) {
		t.Fatalf("wrong offset returned %d bytes and error %v", len(got), readErr)
	}
}

func Test_Log_ReadTruncatedRecord(t *testing.T) {
	for _, size := range []struct {
		name        string
		valueLength int
	}{
		{"bounded", 512},
		{"large", maxSingleReadSize + 1},
	} {
		t.Run(size.name, func(t *testing.T) {
			const key = "key"
			var tests = []struct {
				name          string
				truncatedSize int64
				shortRef      bool
				wantErr       error
				context       string
			}{
				{"short header", HeaderSize - 1, false, io.EOF, "read value header"},
				{"short payload", int64(HeaderSize + len(key) + size.valueLength - 1), false, io.EOF, "read value payload"},
				{"mismatched header before short payload", HeaderSize, true, ErrInvalidRecord, ""},
			}

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					var v = openTestLog(t)
					ref, err := v.Append([]byte(key), bytes.Repeat([]byte{'v'}, size.valueLength))
					if err != nil {
						t.Fatal(err)
					}
					if err = v.file.Truncate(tt.truncatedSize); err != nil {
						t.Fatal(err)
					}
					if tt.shortRef {
						ref.Length--
					}

					got, err := v.Read([]byte(key), ref, true)
					if got != nil || !errors.Is(err, tt.wantErr) || !strings.HasPrefix(err.Error(), tt.context) {
						t.Fatalf("truncated read returned %d bytes and error %v", len(got), err)
					}
				})
			}
		})
	}
}

func Test_Log_ReadDuringAppend(t *testing.T) {
	var v = openTestLog(t)
	var key = []byte("key")
	var value = bytes.Repeat([]byte{'v'}, 512)
	ref, err := v.Append(key, value)
	if err != nil {
		t.Fatal(err)
	}

	var started, finished = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		close(started)
		for range 128 {
			got, readErr := v.Read(key, ref, true)
			if readErr != nil || !bytes.Equal(got, value) {
				t.Errorf("committed record returned %d bytes and error %v during append", len(got), readErr)
				return
			}
		}
	}()
	<-started
	for range 128 {
		if _, err = v.Append(key, value); err != nil {
			break
		}
	}

	<-finished
	if err != nil {
		t.Fatal(err)
	}
}

func Test_Log_WriteFailurePreservesKnownExtent(t *testing.T) {
	var path = filepath.Join(t.TempDir(), "values.log")
	v, err := NewLog(path, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := v.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
			t.Error(closeErr)
		}
	})
	var value = bytes.Repeat([]byte{1}, InlineLimit+1)
	if _, err = v.Append(nil, value); err != nil {
		t.Fatal(err)
	}

	// Keep the known floor even if the observed extent is smaller.
	var known = v.Size() + 1
	if err = v.loadSize(known); err != nil || v.Size() != known {
		t.Fatalf("reconcile extent: size=%d, want %d, err=%v", v.Size(), known, err)
	}
	if err = v.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = v.Append(nil, value)
	if !errors.Is(err, os.ErrClosed) || !strings.Contains(err.Error(), "append value at offset") ||
		!strings.Contains(err.Error(), "stat value log") || v.Size() != known {
		t.Fatalf("failed write and Stat: size=%d, want %d, err=%v", v.Size(), known, err)
	}
}

func Test_Log_SegmentedMmapBoundaries(t *testing.T) {
	type recordCase struct {
		name   string
		key    []byte
		value  []byte
		ref    Ref
		mapped bool
	}

	var (
		dir  = t.TempDir()
		path = filepath.Join(dir, "values.log")
	)

	v, err := NewLog(path, true)
	if err != nil {
		t.Fatal(err)
	}
	var closed bool
	t.Cleanup(func() {
		if closed {
			return
		}
		if closeErr := v.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	var cases []recordCase

	// Record 0 at offset 0.
	var firstKey = []byte("first")
	var firstVal = bytes.Repeat([]byte{0x11}, 512)
	firstRef, err := v.Append(firstKey, firstVal)
	if err != nil {
		t.Fatal(err)
	}
	cases = append(cases, recordCase{name: "segment0 start", key: firstKey, value: firstVal, ref: firstRef, mapped: true})

	// Record ending exactly at segmentSize.
	var exactEndKey = []byte("exact-end")
	var exactEndVal = bytes.Repeat([]byte{0x22}, 512)
	var exactEndSize = uint64(HeaderSize + len(exactEndKey) + len(exactEndVal))
	padLogTo(t, v, segmentSize-exactEndSize)
	exactEndRef, err := v.Append(exactEndKey, exactEndVal)
	if err != nil {
		t.Fatal(err)
	}
	if v.Size() != segmentSize {
		t.Fatalf("size at segment 0 boundary = %d, want %d", v.Size(), segmentSize)
	}
	if gotSegs := segmentCount(v); gotSegs != 1 {
		t.Fatalf("mapped segment count = %d, want 1", gotSegs)
	}
	cases = append(cases, recordCase{name: "segment0 exact end", key: exactEndKey, value: exactEndVal, ref: exactEndRef, mapped: true})

	// Record starting exactly at segmentSize, initially in the unmapped tail.
	var seg1StartKey = []byte("seg1-start")
	var seg1StartVal = bytes.Repeat([]byte{0x33}, 512)
	seg1StartRef, err := v.Append(seg1StartKey, seg1StartVal)
	if err != nil {
		t.Fatal(err)
	}
	if seg1StartRef.Offset != segmentSize || segmentCount(v) != 1 {
		t.Fatalf("seg1 start ref=%+v, segments=%d", seg1StartRef, segmentCount(v))
	}
	assertLogRead(t, v, seg1StartKey, seg1StartRef, seg1StartVal)
	cases = append(cases, recordCase{name: "segment1 start", key: seg1StartKey, value: seg1StartVal, ref: seg1StartRef, mapped: true})

	// Record spanning the boundary between segment 1 and segment 2.
	var crossKey = []byte("cross-boundary")
	var crossVal = bytes.Repeat([]byte{0x44}, 512)
	padLogTo(t, v, 2*segmentSize-17)
	crossRef, err := v.Append(crossKey, crossVal)
	if err != nil {
		t.Fatal(err)
	}
	if crossRef.Offset >= 2*segmentSize || crossRef.Offset+uint64(HeaderSize+len(crossKey)+len(crossVal)) <= 2*segmentSize {
		t.Fatalf("cross record %+v did not span 2*segmentSize", crossRef)
	}
	if gotSegs := segmentCount(v); gotSegs != 2 {
		t.Fatalf("mapped segment count after crossing segment 2 = %d, want 2", gotSegs)
	}
	cases = append(cases, recordCase{name: "cross segment1->segment2", key: crossKey, value: crossVal, ref: crossRef, mapped: false})

	// Record at the exact maximum mapped record size inside segment 2.
	var maxMappedKey = []byte("max-mapped")
	var maxMappedVal = bytes.Repeat([]byte{0x55}, maxMappedRecordSize-HeaderSize-len(maxMappedKey))
	maxMappedRef, err := v.Append(maxMappedKey, maxMappedVal)
	if err != nil {
		t.Fatal(err)
	}
	cases = append(cases, recordCase{name: "exact max mapped record", key: maxMappedKey, value: maxMappedVal, ref: maxMappedRef, mapped: true})

	// Oversized record (1 byte above maxMappedRecordSize) inside segment 2.
	var overKey = []byte("oversized")
	var overVal = bytes.Repeat([]byte{0x66}, maxMappedRecordSize-HeaderSize-len(overKey)+1)
	overRef, err := v.Append(overKey, overVal)
	if err != nil {
		t.Fatal(err)
	}
	cases = append(cases, recordCase{name: "oversized above limit", key: overKey, value: overVal, ref: overRef, mapped: false})

	// Record larger than an entire segment.
	var hugeKey = []byte("huge")
	var hugeVal = bytes.Repeat([]byte{0x77}, segmentSize+128)
	hugeRef, err := v.Append(hugeKey, hugeVal)
	if err != nil {
		t.Fatal(err)
	}
	if gotSegs := segmentCount(v); gotSegs != 3 {
		t.Fatalf("mapped segment count after huge write = %d, want 3", gotSegs)
	}
	cases = append(cases, recordCase{name: "oversized above segment", key: hugeKey, value: hugeVal, ref: hugeRef, mapped: false})

	// Record in the unmapped tail after segment 3.
	var tailKey = []byte("tail")
	var tailVal = bytes.Repeat([]byte{0x88}, 512)
	tailRef, err := v.Append(tailKey, tailVal)
	if err != nil {
		t.Fatal(err)
	}
	if gotSegs := segmentCount(v); gotSegs != 3 {
		t.Fatalf("mapped segment count with unmapped tail = %d, want 3", gotSegs)
	}
	cases = append(cases, recordCase{name: "unmapped tail", key: tailKey, value: tailVal, ref: tailRef, mapped: false})

	for _, tt := range cases {
		t.Run("open/"+tt.name, func(t *testing.T) {
			assertLogRead(t, v, tt.key, tt.ref, tt.value)
		})
	}

	closed = true
	if err = v.Close(); err != nil {
		t.Fatal(err)
	}
	if segmentCount(v) != 0 {
		t.Fatal("segments remained mapped after Close")
	}
	if _, err = v.Read(firstKey, firstRef, true); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("read after Close returned %v, want os.ErrClosed", err)
	}

	// Reopen and verify full mapped coverage is restored.
	reopened, err := NewLog(path, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := reopened.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	if gotSegs := segmentCount(reopened); gotSegs != 3 {
		t.Fatalf("reopened mapped segment count = %d, want 3", gotSegs)
	}

	for _, tt := range cases {
		t.Run("reopened/"+tt.name, func(t *testing.T) {
			assertLogRead(t, reopened, tt.key, tt.ref, tt.value)
		})
	}

	// Grow reopened log across segment 4 and read from newly mapped segment.
	padLogTo(t, reopened, 4*segmentSize-exactEndSize)
	seg4EndRef, err := reopened.Append(exactEndKey, exactEndVal)
	if err != nil {
		t.Fatal(err)
	}
	if gotSegs := segmentCount(reopened); gotSegs != 4 {
		t.Fatalf("reopened grown mapped segment count = %d, want 4", gotSegs)
	}
	assertLogRead(t, reopened, exactEndKey, seg4EndRef, exactEndVal)
}

func Test_Log_MappedCorruptionPolicy(t *testing.T) {
	var v = openTestLog(t)
	var key = []byte("mapped-key")
	var value = bytes.Repeat([]byte{'v'}, 512)
	ref, err := v.Append(key, value)
	if err != nil {
		t.Fatal(err)
	}

	var crossKey = []byte("cross-key")
	padLogTo(t, v, segmentSize-20)
	crossRef, err := v.Append(crossKey, value)
	if err != nil {
		t.Fatal(err)
	}
	padLogTo(t, v, 2*segmentSize)
	if gotSegs := segmentCount(v); gotSegs != 2 {
		t.Fatalf("mapped segment count = %d, want 2", gotSegs)
	}

	var targets = []struct {
		name string
		key  []byte
		ref  Ref
	}{
		{"mapped", key, ref},
		{"cross-boundary", crossKey, crossRef},
	}

	for _, target := range targets {
		t.Run(target.name, func(t *testing.T) {
			var raw = make([]byte, HeaderSize+len(target.key)+len(value))
			if _, readErr := v.file.ReadAt(raw, int64(target.ref.Offset)); readErr != nil {
				t.Fatal(readErr)
			}

			// Corrupt value payload: verified detects, unverified returns corrupted bytes.
			var valueOffset = int64(target.ref.Offset) + HeaderSize + int64(len(target.key))
			if _, writeErr := v.file.WriteAt([]byte{'x'}, valueOffset); writeErr != nil {
				t.Fatal(writeErr)
			}
			if _, readErr := v.Read(target.key, target.ref, true); !errors.Is(readErr, ErrInvalidRecord) {
				t.Fatalf("verified read of corrupted value returned %v, want ErrInvalidRecord", readErr)
			}
			got, readErr := v.Read(target.key, target.ref, false)
			if readErr != nil || len(got) != len(value) || got[0] != 'x' {
				t.Fatalf("unverified read of corrupted value returned len=%d, err=%v", len(got), readErr)
			}

			// Restore value byte and overwrite CRC with IEEE instead of CRC32C.
			if _, writeErr := v.file.WriteAt(value[:1], valueOffset); writeErr != nil {
				t.Fatal(writeErr)
			}
			var ieee [4]byte
			binary.LittleEndian.PutUint32(ieee[:], crc32.ChecksumIEEE(raw[4:]))
			if _, writeErr := v.file.WriteAt(ieee[:], int64(target.ref.Offset)); writeErr != nil {
				t.Fatal(writeErr)
			}
			if _, readErr = v.Read(target.key, target.ref, true); !errors.Is(readErr, ErrInvalidRecord) {
				t.Fatalf("verified read of IEEE checksum returned %v, want ErrInvalidRecord", readErr)
			}
			if got, readErr = v.Read(target.key, target.ref, false); readErr != nil || !bytes.Equal(got, value) {
				t.Fatalf("unverified read with wrong checksum returned len=%d, err=%v", len(got), readErr)
			}

			// Restore CRC32C and corrupt key byte: both modes must reject.
			if _, writeErr := v.file.WriteAt(raw[:4], int64(target.ref.Offset)); writeErr != nil {
				t.Fatal(writeErr)
			}
			var keyOffset = int64(target.ref.Offset) + HeaderSize
			if _, writeErr := v.file.WriteAt([]byte{'z'}, keyOffset); writeErr != nil {
				t.Fatal(writeErr)
			}
			if _, readErr = v.Read(target.key, target.ref, false); !errors.Is(readErr, ErrInvalidRecord) {
				t.Fatalf("unverified read of corrupted key returned %v, want ErrInvalidRecord", readErr)
			}
			if _, readErr = v.Read(target.key, target.ref, true); !errors.Is(readErr, ErrInvalidRecord) {
				t.Fatalf("verified read of corrupted key returned %v, want ErrInvalidRecord", readErr)
			}

			// Restore key byte and corrupt header length: both modes must reject.
			if _, writeErr := v.file.WriteAt(target.key[:1], keyOffset); writeErr != nil {
				t.Fatal(writeErr)
			}
			if _, writeErr := v.file.WriteAt([]byte{0xff}, int64(target.ref.Offset)+6); writeErr != nil {
				t.Fatal(writeErr)
			}
			if _, readErr = v.Read(target.key, target.ref, false); !errors.Is(readErr, ErrInvalidRecord) {
				t.Fatalf("unverified read of corrupted header returned %v, want ErrInvalidRecord", readErr)
			}
			if _, readErr = v.Read(target.key, target.ref, true); !errors.Is(readErr, ErrInvalidRecord) {
				t.Fatalf("verified read of corrupted header returned %v, want ErrInvalidRecord", readErr)
			}
		})
	}
}

func Test_Log_MmapFailureFallback(t *testing.T) {
	t.Run("fail at segment 0", func(t *testing.T) {
		var v = openTestLog(t)
		v.mapFn = func(offset int64, length int) ([]byte, error) {
			return nil, syscall.ENOMEM
		}

		var key = []byte("fallback")
		var value = bytes.Repeat([]byte{0xab}, 512)
		ref, err := v.Append(key, value)
		if err != nil {
			t.Fatal(err)
		}
		padLogTo(t, v, segmentSize+1024)
		if segmentCount(v) != 0 || !v.mapDisabled {
			t.Fatalf("segments=%d, mapDisabled=%t, want 0 and true", segmentCount(v), v.mapDisabled)
		}
		assertLogRead(t, v, key, ref, value)
	})

	t.Run("fail at segment 1 preserves segment 0", func(t *testing.T) {
		var v = openTestLog(t)
		v.mapFn = func(offset int64, length int) ([]byte, error) {
			if offset > 0 {
				return nil, syscall.ENOMEM
			}

			return mapFileSegment(v.file, offset, length)
		}

		var seg0Key = []byte("seg0")
		var seg0Val = bytes.Repeat([]byte{0x12}, 512)
		seg0Ref, err := v.Append(seg0Key, seg0Val)
		if err != nil {
			t.Fatal(err)
		}
		padLogTo(t, v, segmentSize)

		var seg1Key = []byte("seg1")
		var seg1Val = bytes.Repeat([]byte{0x34}, 512)
		seg1Ref, err := v.Append(seg1Key, seg1Val)
		if err != nil {
			t.Fatal(err)
		}
		padLogTo(t, v, 2*segmentSize+1024)

		if segmentCount(v) != 1 || !v.mapDisabled {
			t.Fatalf("segments=%d, mapDisabled=%t, want 1 and true", segmentCount(v), v.mapDisabled)
		}
		assertLogRead(t, v, seg0Key, seg0Ref, seg0Val)
		assertLogRead(t, v, seg1Key, seg1Ref, seg1Val)
	})
}

func Test_Log_ConcurrentReadersMultiSegmentGrowth(t *testing.T) {
	type committed struct {
		key   []byte
		value []byte
		ref   Ref
	}

	var v = openTestLog(t)
	var records []committed
	for i := range 24 {
		var key = []byte(fmt.Sprintf("seed-%02d", i))
		var value = bytes.Repeat([]byte{byte(i + 1)}, 512)
		ref, err := v.Append(key, value)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, committed{key: key, value: value, ref: ref})
	}

	// Include a record spanning segment 0 -> segment 1 once growth crosses segmentSize.
	padLogTo(t, v, segmentSize-19)
	var crossKey = []byte("cross")
	var crossVal = bytes.Repeat([]byte{0x5a}, 512)
	crossRef, err := v.Append(crossKey, crossVal)
	if err != nil {
		t.Fatal(err)
	}
	records = append(records, committed{key: crossKey, value: crossVal, ref: crossRef})

	var (
		stop    = make(chan struct{})
		wg      sync.WaitGroup
		batch   = MakeBatch(v)
		chunk   = bytes.Repeat([]byte{0x7e}, 32<<10)
		writeNo int
	)

	for r := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var verify = id%2 == 0
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
					var rec = records[i%len(records)]
					got, readErr := v.Read(rec.key, rec.ref, verify)
					if readErr != nil || !bytes.Equal(got, rec.value) {
						t.Errorf("reader %d record %q returned len=%d, err=%v", id, rec.key, len(got), readErr)
						return
					}
				}
			}
		}(r)
	}

	for v.Size() < 3*segmentSize+65536 {
		var key = []byte(fmt.Sprintf("grow-%05d", writeNo))
		writeNo++
		if _, err = batch.Append(key, chunk); err != nil {
			break
		}
	}

	if err == nil {
		err = batch.Flush()
	}
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if gotSegs := segmentCount(v); gotSegs != 3 {
		t.Fatalf("mapped segment count = %d, want 3", gotSegs)
	}
}

func padLogTo(t testing.TB, v *Log, target uint64) {
	t.Helper()
	var key = []byte("pad")
	const minRecord = HeaderSize + 3 + InlineLimit + 1
	const maxChunk = 64 << 10
	for v.Size() < target {
		var remaining = target - v.Size()
		var recordBytes = remaining
		if recordBytes > maxChunk {
			recordBytes = min(maxChunk, remaining-minRecord)
		}

		var valLen = int(recordBytes) - HeaderSize - len(key)
		if _, err := v.Append(key, bytes.Repeat([]byte{'p'}, valLen)); err != nil {
			t.Fatal(err)
		}
	}

	if v.Size() != target {
		t.Fatalf("padded log to %d, want %d", v.Size(), target)
	}
}

func segmentCount(v *Log) (count int) {
	if table := v.segments.Load(); table != nil {
		return len(*table)
	}

	return 0
}

func assertLogRead(t *testing.T, v *Log, key []byte, ref Ref, want []byte) {
	t.Helper()
	for _, verify := range []bool{false, true} {
		got, err := v.Read(key, ref, verify)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("read(verify=%t) returned len=%d, err=%v", verify, len(got), err)
		}

		// Mutate caller slice and re-read to verify ownership.
		got[0] ^= 0xff
		gotAgain, err := v.Read(key, ref, verify)
		if err != nil || !bytes.Equal(gotAgain, want) {
			t.Fatalf("read after caller mutation(verify=%t) returned len=%d, err=%v", verify, len(gotAgain), err)
		}
	}
}

func Test_Log_ReadEntry(t *testing.T) {
	var tests = []struct {
		name      string
		key       []byte
		valueSize int
		mapped    bool
	}{
		{name: "unmapped_small", key: []byte("small-key"), valueSize: 512},
		{name: "unmapped_small_empty_key", key: nil, valueSize: 512},
		{name: "unmapped_large", key: []byte("large-key"), valueSize: maxSingleReadSize + 1},
		{name: "mapped_small", key: []byte("mapped-key"), valueSize: 512, mapped: true},
		{name: "mapped_empty_key", key: nil, valueSize: 512, mapped: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				v     = openTestLog(t)
				value = bytes.Repeat([]byte{'v'}, tt.valueSize)
			)

			ref, err := v.Append(tt.key, value)
			if err != nil {
				t.Fatal(err)
			}
			if tt.mapped {
				padLogTo(t, v, segmentSize)
				if segmentCount(v) < 1 {
					t.Fatalf("expected mapped segment, got %d", segmentCount(v))
				}
			}

			for _, verify := range []bool{false, true} {
				gotKey, gotVal, err := v.ReadEntry(tt.key, ref, verify)
				if err != nil {
					t.Fatalf("ReadEntry(verify=%t) error: %v", verify, err)
				}
				if gotKey == nil || gotVal == nil {
					t.Fatalf("ReadEntry(verify=%t) returned nil slice: key=%v val=%v", verify, gotKey == nil, gotVal == nil)
				}
				if !bytes.Equal(gotKey, tt.key) || !bytes.Equal(gotVal, value) {
					t.Fatalf("ReadEntry(verify=%t) mismatch", verify)
				}
				if cap(gotKey) != len(gotKey) || cap(gotVal) != len(gotVal) {
					t.Fatalf("ReadEntry(verify=%t) caps = (%d, %d), want (%d, %d)", verify, cap(gotKey), cap(gotVal), len(gotKey), len(gotVal))
				}

				extKey, extVal := append(gotKey, 'k'), append(gotVal, 'x')
				if !bytes.Equal(gotKey, tt.key) || !bytes.Equal(gotVal, value) || extKey[len(gotKey)] != 'k' || extVal[len(gotVal)] != 'x' {
					t.Fatalf("ReadEntry(verify=%t) append aliased sibling slice", verify)
				}
			}

			// Corrupt value payload byte and read from a cold log handle: verified rejects, unverified returns mutated byte.
			var valueOffset = int64(ref.Offset) + HeaderSize + int64(len(tt.key))
			if _, err = v.file.WriteAt([]byte{'z'}, valueOffset); err != nil {
				t.Fatal(err)
			}
			corruptLog, err := NewLog(v.file.Name(), false)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if closeErr := corruptLog.Close(); closeErr != nil {
					t.Error(closeErr)
				}
			})
			if _, _, err = corruptLog.ReadEntry(tt.key, ref, true); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("verified ReadEntry on corrupted value = %v, want ErrInvalidRecord", err)
			}
			gotKey, gotVal, err := corruptLog.ReadEntry(tt.key, ref, false)
			if err != nil || !bytes.Equal(gotKey, tt.key) || gotVal[0] != 'z' {
				t.Fatalf("unverified ReadEntry on corrupted value returned len=%d, err=%v", len(gotVal), err)
			}
		})
	}
}

func Test_Log_SyncError(t *testing.T) {
	var (
		v       = openTestLog(t)
		errSync = errors.New("injected value log sync failure")
	)

	v.syncFn = func() error {
		return errSync
	}

	var err = v.Sync()
	if !errors.Is(err, errSync) || !strings.Contains(err.Error(), "sync value log") {
		t.Fatalf("Sync error = %v, want wrapped %v", err, errSync)
	}
}

func Test_Log_ReadViewAndSection(t *testing.T) {
	var tests = []struct {
		name      string
		key       []byte
		valueSize int
		mapped    bool
		crossSeg  bool
	}{
		{name: "unmapped_small", key: []byte("small-key"), valueSize: 512},
		{name: "unmapped_empty_key", key: nil, valueSize: 512},
		{name: "unmapped_large", key: []byte("large-key"), valueSize: maxSingleReadSize + 512},
		{name: "mapped_small", key: []byte("mapped-key"), valueSize: 512, mapped: true},
		{name: "mapped_empty_key", key: nil, valueSize: 512, mapped: true},
		{name: "oversized_in_mapped_seg", key: []byte("over-key"), valueSize: maxMappedRecordSize + 128, mapped: true},
		{name: "cross_segment", key: []byte("cross-key"), valueSize: 512, mapped: true, crossSeg: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				v       = openTestLog(t)
				value   = make([]byte, tt.valueSize)
				scratch []byte
			)

			for i := range value {
				value[i] = byte(i%251 + 1)
			}

			if tt.crossSeg {
				padLogTo(t, v, segmentSize-17)
			}

			ref, err := v.Append(tt.key, value)
			if err != nil {
				t.Fatal(err)
			}

			if tt.mapped {
				var target = uint64(segmentSize)
				if tt.crossSeg {
					target = 2 * segmentSize
				}
				if v.Size() < target {
					padLogTo(t, v, target)
				}
			}

			var wantMapped = tt.mapped && !tt.crossSeg && HeaderSize+len(tt.key)+tt.valueSize <= maxMappedRecordSize
			for _, verify := range []bool{false, true} {
				gotMapped, ok, err := v.ReadMappedView(tt.key, ref, verify)
				if err != nil {
					t.Fatalf("ReadMappedView(verify=%t) error: %v", verify, err)
				}
				if ok != wantMapped {
					t.Fatalf("ReadMappedView(verify=%t) ok=%t, want %t", verify, ok, wantMapped)
				}
				if ok && (!bytes.Equal(gotMapped, value) || cap(gotMapped) != len(gotMapped)) {
					t.Fatalf("ReadMappedView(verify=%t) mismatch or uncapped slice", verify)
				}

				gotView, err := v.ReadView(tt.key, ref, &scratch, verify)
				if err != nil {
					t.Fatalf("ReadView(verify=%t) error: %v", verify, err)
				}
				if !bytes.Equal(gotView, value) || cap(gotView) != len(gotView) {
					t.Fatalf("ReadView(verify=%t) mismatch or uncapped slice", verify)
				}

				gotNilScratch, err := v.ReadView(tt.key, ref, nil, verify)
				if err != nil || !bytes.Equal(gotNilScratch, value) {
					t.Fatalf("ReadView(nil scratch, verify=%t) failed: %v", verify, err)
				}

				mappedSlice, section, err := v.OpenValueSection(tt.key, ref, verify)
				if err != nil {
					t.Fatalf("OpenValueSection(verify=%t) error: %v", verify, err)
				}
				switch wantMapped {
				case true:
					if section != nil || !bytes.Equal(mappedSlice, value) {
						t.Fatalf("OpenValueSection(verify=%t) expected mapped slice", verify)
					}
				default:
					if mappedSlice != nil || section == nil {
						t.Fatalf("OpenValueSection(verify=%t) expected section reader", verify)
					}

					data, readErr := io.ReadAll(section)
					if readErr != nil || !bytes.Equal(data, value) {
						t.Fatalf("SectionReader ReadAll(verify=%t) len=%d, err=%v", verify, len(data), readErr)
					}
				}
			}

			// Corrupt value payload byte and verify on a cold log handle.
			var valueOffset = int64(ref.Offset) + HeaderSize + int64(len(tt.key))
			if _, err = v.file.WriteAt([]byte{value[0] ^ 0xff}, valueOffset); err != nil {
				t.Fatal(err)
			}
			corruptLog, err := NewLog(v.file.Name(), false)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if closeErr := corruptLog.Close(); closeErr != nil {
					t.Error(closeErr)
				}
			})
			if _, err = corruptLog.ReadView(tt.key, ref, &scratch, true); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("verified ReadView on corrupted value = %v, want ErrInvalidRecord", err)
			}
			if _, _, err = corruptLog.OpenValueSection(tt.key, ref, true); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("verified OpenValueSection on corrupted value = %v, want ErrInvalidRecord", err)
			}

			// Mismatched key must be rejected in both modes.
			var wrongKey = append(bytes.Clone(tt.key), 'x')
			if _, err = corruptLog.ReadView(wrongKey, ref, &scratch, false); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("ReadView with wrong key = %v, want ErrInvalidRecord", err)
			}
			if _, _, err = corruptLog.OpenValueSection(wrongKey, ref, false); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("OpenValueSection with wrong key = %v, want ErrInvalidRecord", err)
			}
		})
	}
}

func Test_Log_TailBlockCache(t *testing.T) {
	t.Run("cold_to_warm_zero_alloc_and_same_block_append", func(t *testing.T) {
		var (
			v   = openTestLog(t)
			k1  = []byte("tail-k1")
			v1  = bytes.Repeat([]byte{0x11}, 512)
			k2  = []byte("tail-k2")
			v2  = bytes.Repeat([]byte{0x22}, 512)
			k3  = []byte("tail-k3")
			v3  = bytes.Repeat([]byte{0x33}, 512)
			scr []byte
		)

		ref1, err := v.Append(k1, v1)
		if err != nil {
			t.Fatal(err)
		}
		if segmentCount(v) != 0 {
			t.Fatalf("segmentCount = %d, want 0 below 4 MiB", segmentCount(v))
		}
		if _, ok, mappedErr := v.ReadMappedView(k1, ref1, true); mappedErr != nil || ok {
			t.Fatalf("ReadMappedView unmapped tail = (%t, %v), want (false, nil)", ok, mappedErr)
		}

		// Cold read populates tailBlocks[0].
		got1, ok, err := v.ReadDirectView(k1, ref1, true)
		if err != nil || !ok || !bytes.Equal(got1, v1) || cap(got1) != len(got1) {
			t.Fatalf("cold ReadDirectView = (ok=%t, len=%d, err=%v)", ok, len(got1), err)
		}
		var blk = v.tailBlocks[0].Load()
		if blk == nil || blk.segIdx != 0 || uint64(len(blk.data)) != v.Size() {
			t.Fatalf("unexpected tail block after cold read: %+v", blk)
		}

		// Warm hits via ReadDirectView and ReadView must be zero-alloc.
		if allocs := testing.AllocsPerRun(100, func() {
			val, hit, readErr := v.ReadDirectView(k1, ref1, true)
			if readErr != nil || !hit || len(val) != len(v1) {
				t.Fatalf("warm ReadDirectView = (%t, %d, %v)", hit, len(val), readErr)
			}
		}); allocs != 0 {
			t.Fatalf("warm ReadDirectView allocated %.2f allocs/op, want 0", allocs)
		}

		if allocs := testing.AllocsPerRun(100, func() {
			val, readErr := v.ReadView(k1, ref1, &scr, true)
			if readErr != nil || len(val) != len(v1) {
				t.Fatalf("warm ReadView = (%d, %v)", len(val), readErr)
			}
		}); allocs != 0 {
			t.Fatalf("warm ReadView allocated %.2f allocs/op, want 0", allocs)
		}

		// Append more records into the same 64 KiB block and verify both old and new reads.
		ref2, err := v.Append(k2, v2)
		if err != nil {
			t.Fatal(err)
		}
		ref3, err := v.Append(k3, v3)
		if err != nil {
			t.Fatal(err)
		}

		got1Again, ok, err := v.ReadDirectView(k1, ref1, true)
		if err != nil || !ok || !bytes.Equal(got1Again, v1) {
			t.Fatalf("old record after append = (ok=%t, err=%v)", ok, err)
		}
		got3, ok, err := v.ReadDirectView(k3, ref3, true)
		if err != nil || !ok || !bytes.Equal(got3, v3) {
			t.Fatalf("new record in same block = (ok=%t, len=%d, err=%v)", ok, len(got3), err)
		}
		blk = v.tailBlocks[0].Load()
		if blk == nil || blk.segIdx != 0 || uint64(len(blk.data)) != v.Size() {
			t.Fatalf("refreshed tail block len = %d, want %d", len(blk.data), v.Size())
		}

		got2, err := v.Read(k2, ref2, true)
		if err != nil || !bytes.Equal(got2, v2) {
			t.Fatalf("Read(k2) from updated tail block = (len=%d, err=%v)", len(got2), err)
		}
		got2Key, got2Val, err := v.ReadEntry(k2, ref2, true)
		if err != nil || !bytes.Equal(got2Key, k2) || !bytes.Equal(got2Val, v2) {
			t.Fatalf("ReadEntry(k2) from updated tail block = %v", err)
		}
	})

	t.Run("cross_block_and_4mib_promotion_reclaims_tail_blocks", func(t *testing.T) {
		var (
			v   = openTestLog(t)
			scr []byte
		)

		// Record spanning the 64 KiB block boundary must fall back cleanly without failing.
		padLogTo(t, v, tailBlockSize-20)
		var (
			crossKey = []byte("cross-64k")
			crossVal = bytes.Repeat([]byte{0x44}, 512)
		)

		crossRef, err := v.Append(crossKey, crossVal)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok, dirErr := v.ReadDirectView(crossKey, crossRef, true); dirErr != nil || ok {
			t.Fatalf("cross-block ReadDirectView = (%t, %v), want (false, nil)", ok, dirErr)
		}
		gotCross, err := v.ReadView(crossKey, crossRef, &scr, true)
		if err != nil || !bytes.Equal(gotCross, crossVal) {
			t.Fatalf("cross-block ReadView = (len=%d, err=%v)", len(gotCross), err)
		}

		// Populate tail block 1 with a single-block record before crossing 4 MiB.
		var (
			blk1Key = []byte("blk1")
			blk1Val = bytes.Repeat([]byte{0x55}, 512)
		)

		blk1Ref, err := v.Append(blk1Key, blk1Val)
		if err != nil {
			t.Fatal(err)
		}
		gotBlk1, ok, err := v.ReadDirectView(blk1Key, blk1Ref, true)
		if err != nil || !ok || !bytes.Equal(gotBlk1, blk1Val) {
			t.Fatalf("blk1 ReadDirectView = (%t, %v)", ok, err)
		}
		if blk := v.tailBlocks[1].Load(); blk == nil || blk.segIdx != 0 {
			t.Fatalf("tailBlocks[1] = %+v, want segIdx=0", blk)
		}

		// Cross 4 MiB boundary: segment 0 becomes mmap'd and segIdx < 1 tail blocks are cleared.
		padLogTo(t, v, segmentSize)
		if segmentCount(v) != 1 {
			t.Fatalf("segmentCount = %d, want 1", segmentCount(v))
		}
		for i := range v.tailBlocks {
			if blk := v.tailBlocks[i].Load(); blk != nil {
				t.Fatalf("tailBlocks[%d] not cleared on segment 0 promotion: %+v", i, blk)
			}
		}

		if gotMapped, mappedOk, mapErr := v.ReadMappedView(blk1Key, blk1Ref, true); mapErr != nil || !mappedOk || !bytes.Equal(gotMapped, blk1Val) {
			t.Fatalf("promoted ReadMappedView = (%t, %v)", mappedOk, mapErr)
		}

		// Append into segment 1 unmapped tail and ensure tailBlocks caches segIdx == 1.
		var (
			seg1Key = []byte("seg1-tail")
			seg1Val = bytes.Repeat([]byte{0x66}, 512)
		)

		seg1Ref, err := v.Append(seg1Key, seg1Val)
		if err != nil {
			t.Fatal(err)
		}
		gotSeg1, ok, err := v.ReadDirectView(seg1Key, seg1Ref, true)
		if err != nil || !ok || !bytes.Equal(gotSeg1, seg1Val) {
			t.Fatalf("seg1 tail ReadDirectView = (%t, %v)", ok, err)
		}
		if blk := v.tailBlocks[0].Load(); blk == nil || blk.segIdx != 1 {
			t.Fatalf("seg1 tailBlocks[0] = %+v, want segIdx=1", blk)
		}
	})

	t.Run("checksum_verification_on_cached_tail_block", func(t *testing.T) {
		var (
			path  = filepath.Join(t.TempDir(), "values.log")
			key   = []byte("corrupt-cached-tail")
			value = bytes.Repeat([]byte{0x77}, 512)
		)

		v, err := NewLog(path, true)
		if err != nil {
			t.Fatal(err)
		}
		ref, err := v.Append(key, value)
		if err != nil {
			t.Fatal(err)
		}
		var valueOffset = int64(ref.Offset) + HeaderSize + int64(len(key))
		if _, err = v.file.WriteAt([]byte{0x99}, valueOffset); err != nil {
			t.Fatal(err)
		}
		if err = v.Close(); err != nil {
			t.Fatal(err)
		}

		// Unverified read populates tailBlocks[0] with the corrupted bytes; verified reads
		// against that cached block must still reject CRC mismatch.
		reopened, err := NewLog(path, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if closeErr := reopened.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		})

		got, ok, err := reopened.ReadDirectView(key, ref, false)
		if err != nil || !ok || len(got) != len(value) || got[0] != 0x99 {
			t.Fatalf("unverified ReadDirectView = (ok=%t, len=%d, err=%v)", ok, len(got), err)
		}
		if reopened.tailBlocks[0].Load() == nil {
			t.Fatal("expected unverified read to cache tailBlocks[0]")
		}

		if _, ok, err = reopened.ReadDirectView(key, ref, true); !errors.Is(err, ErrInvalidRecord) || ok {
			t.Fatalf("verified ReadDirectView on cached corrupt block = (%t, %v), want (false, ErrInvalidRecord)", ok, err)
		}
		if _, err = reopened.ReadView(key, ref, nil, true); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("verified ReadView on cached corrupt block = %v, want ErrInvalidRecord", err)
		}
		if _, err = reopened.Read(key, ref, true); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("verified Read on cached corrupt block = %v, want ErrInvalidRecord", err)
		}
		if _, _, err = reopened.ReadEntry(key, ref, true); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("verified ReadEntry on cached corrupt block = %v, want ErrInvalidRecord", err)
		}
	})
}

func Test_Log_TailBlockConcurrentGrowthAndPromotion(t *testing.T) {
	type committed struct {
		key   []byte
		value []byte
		ref   Ref
	}

	var (
		v       = openTestLog(t)
		records []committed
	)

	// Seed records inside tail block 0 before concurrent reads and growth.
	for i := range 16 {
		var key = []byte(fmt.Sprintf("tail-seed-%02d", i))
		var value = bytes.Repeat([]byte{byte(i + 1)}, 512)
		ref, err := v.Append(key, value)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, committed{key: key, value: value, ref: ref})
	}

	var (
		stop    = make(chan struct{})
		wg      sync.WaitGroup
		writeCh = make(chan error, 1)
	)

	for r := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var scr []byte
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}

				var (
					rec    = records[(i+id)%len(records)]
					verify = (i+id)%2 == 0
				)

				switch (i + id) % 4 {
				case 0:
					got, ok, err := v.ReadDirectView(rec.key, rec.ref, verify)
					if err != nil || (ok && !bytes.Equal(got, rec.value)) {
						t.Errorf("ReadDirectView(%q): ok=%t, err=%v", rec.key, ok, err)
						return
					}
				case 1:
					got, err := v.ReadView(rec.key, rec.ref, &scr, verify)
					if err != nil || !bytes.Equal(got, rec.value) {
						t.Errorf("ReadView(%q): len=%d, err=%v", rec.key, len(got), err)
						return
					}
				case 2:
					got, err := v.Read(rec.key, rec.ref, verify)
					if err != nil || !bytes.Equal(got, rec.value) {
						t.Errorf("Read(%q): len=%d, err=%v", rec.key, len(got), err)
						return
					}
				default:
					gk, gv, err := v.ReadEntry(rec.key, rec.ref, verify)
					if err != nil || !bytes.Equal(gk, rec.key) || !bytes.Equal(gv, rec.value) {
						t.Errorf("ReadEntry(%q): err=%v", rec.key, err)
						return
					}
				}
			}
		}(r)
	}

	go func() {
		var (
			val = bytes.Repeat([]byte{0x5a}, 16<<10)
			seq int
		)

		for v.Size() < 2*segmentSize+tailBlockSize {
			var key = []byte(fmt.Sprintf("tail-grow-%05d", seq))
			seq++
			if _, err := v.Append(key, val); err != nil {
				writeCh <- err
				return
			}
		}

		writeCh <- nil
	}()

	var writeErr = <-writeCh
	close(stop)
	wg.Wait()
	if writeErr != nil {
		t.Fatal(writeErr)
	}

	var mapped = segmentCount(v)
	if mapped != 2 {
		t.Fatalf("segmentCount = %d, want 2", mapped)
	}
	for i := range v.tailBlocks {
		if blk := v.tailBlocks[i].Load(); blk != nil && blk.segIdx < uint64(mapped) {
			t.Fatalf("stale tail block retained at %d: segIdx=%d < mapped=%d", i, blk.segIdx, mapped)
		}
	}
}

func Test_Log_SyncMode(t *testing.T) {
	var invalidPath = filepath.Join(t.TempDir(), "invalid.log")
	if _, err := NewLogWithSyncMode(invalidPath, true, SyncMode(99)); !errors.Is(err, ErrInvalidSyncMode) {
		t.Fatalf("NewLogWithSyncMode(invalid) error = %v, want %v", err, ErrInvalidSyncMode)
	}

	var modes = []struct {
		name string
		mode SyncMode
	}{
		{name: "SyncFull", mode: SyncFull},
		{name: "SyncNormal", mode: SyncNormal},
		{name: "SyncNone", mode: SyncNone},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			var (
				path  = filepath.Join(t.TempDir(), "values.log")
				key   = []byte("sync-key")
				value = bytes.Repeat([]byte{0x61}, 256)
			)

			v, err := NewLogWithSyncMode(path, true, tc.mode)
			if err != nil {
				t.Fatal(err)
			}

			ref, err := v.Append(key, value)
			if err != nil {
				t.Fatal(err)
			}
			if err = v.Sync(); err != nil {
				t.Fatal(err)
			}
			if err = v.Close(); err != nil {
				t.Fatal(err)
			}

			reopened, err := NewLogWithSyncMode(path, false, tc.mode)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if closeErr := reopened.Close(); closeErr != nil {
					t.Error(closeErr)
				}
			})

			got, err := reopened.Read(key, ref, true)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, value) {
				t.Fatal("reopened value mismatch")
			}
		})
	}
}

func Test_Log_NewLogWithSyncMode_openError(t *testing.T) {
	var dir = t.TempDir()
	var missing = filepath.Join(dir, "missing.log")
	if _, err := NewLogWithSyncMode(missing, false, SyncFull); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "open value log") {
		t.Fatalf("NewLogWithSyncMode(missing) = %v, want wrapped os.ErrNotExist", err)
	}

	if _, err := NewLogWithSyncMode(dir, false, SyncFull); err == nil || !strings.Contains(err.Error(), "open value log") {
		t.Fatalf("NewLogWithSyncMode(dir) = %v, want open value log error", err)
	}

	var existing = filepath.Join(dir, "existing.log")
	if err := os.WriteFile(existing, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewLogWithSyncMode(existing, true, SyncNormal); !errors.Is(err, os.ErrExist) {
		t.Fatalf("NewLogWithSyncMode(existing, create=true) = %v, want os.ErrExist", err)
	}
}

func Test_Log_SetFaultHooks(t *testing.T) {
	var (
		v          = openTestLog(t)
		writeCalls int
		syncCalls  int
		errWrite   = errors.New("injected write error")
		errSync    = errors.New("injected sync error")
		key        = []byte("hook-key")
		val        = bytes.Repeat([]byte("a"), 128)
	)

	v.SetFaultHooks(
		func(offset uint64, records []byte) (int, error) {
			writeCalls++
			return v.file.WriteAt(records, int64(offset))
		},
		func() error {
			syncCalls++
			return v.file.Sync()
		},
	)

	ref, err := v.Append(key, val)
	if err != nil {
		t.Fatal(err)
	}
	if err = v.Sync(); err != nil {
		t.Fatal(err)
	}
	if writeCalls != 1 || syncCalls != 1 {
		t.Fatalf("hook calls = (write=%d, sync=%d), want (1, 1)", writeCalls, syncCalls)
	}
	assertLogRead(t, v, key, ref, val)

	v.SetFaultHooks(
		func(uint64, []byte) (int, error) { return 0, errWrite },
		func() error { return errSync },
	)

	if _, err = v.Append(key, val); !errors.Is(err, errWrite) {
		t.Fatalf("Append with writeFn error = %v, want %v", err, errWrite)
	}
	if err = v.Sync(); !errors.Is(err, errSync) {
		t.Fatalf("Sync with syncFn error = %v, want %v", err, errSync)
	}
}

func Test_Log_ReadEntry_LargeAndErrors(t *testing.T) {
	t.Run("large uncached records", func(t *testing.T) {
		type testcase struct {
			name string
			key  []byte
		}

		var tests = []testcase{
			{name: "with key", key: []byte("large-entry-key")},
			{name: "empty key", key: nil},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				var (
					v     = openTestLog(t)
					value = bytes.Repeat([]byte{'L'}, tailBlockSize+1024)
				)

				ref, err := v.Append(tt.key, value)
				if err != nil {
					t.Fatal(err)
				}

				for _, verify := range []bool{false, true} {
					gotKey, gotVal, readErr := v.ReadEntry(tt.key, ref, verify)
					if readErr != nil {
						t.Fatalf("ReadEntry(verify=%t) error = %v", verify, readErr)
					}
					if !bytes.Equal(gotKey, tt.key) || !bytes.Equal(gotVal, value) {
						t.Fatalf("ReadEntry(verify=%t) mismatch", verify)
					}
					if cap(gotKey) != len(gotKey) || cap(gotVal) != len(gotVal) {
						t.Fatalf("ReadEntry(verify=%t) caps = (%d, %d), want (%d, %d)", verify, cap(gotKey), cap(gotVal), len(gotKey), len(gotVal))
					}
				}
			})
		}
	})

	t.Run("bounds and corruption errors", func(t *testing.T) {
		var (
			v     = openTestLog(t)
			key   = []byte("large-err-key")
			value = bytes.Repeat([]byte{'E'}, tailBlockSize+512)
		)

		ref, err := v.Append(key, value)
		if err != nil {
			t.Fatal(err)
		}

		// validateReadBounds failures.
		if _, _, err = v.ReadEntry(make([]byte, math.MaxUint16+1), ref, true); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("oversized key ReadEntry = %v, want ErrInvalidRecord", err)
		}
		if _, _, err = v.ReadEntry(key, Ref{Offset: ref.Offset, Length: InlineLimit}, true); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("inline length ReadEntry = %v, want ErrInvalidRecord", err)
		}
		if _, _, err = v.ReadEntry(key, Ref{Offset: v.Size() + 1, Length: ref.Length}, true); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("out-of-bounds offset ReadEntry = %v, want ErrInvalidRecord", err)
		}

		// Key mismatch without and with checksum.
		if _, _, err = v.ReadEntry([]byte("wrong-key-len"), ref, false); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("wrong key length ReadEntry = %v, want ErrInvalidRecord", err)
		}
		if _, _, err = v.ReadEntry([]byte("other-err-key"), ref, true); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("wrong key content ReadEntry = %v, want ErrInvalidRecord", err)
		}

		// Corrupt payload CRC.
		if _, err = v.file.WriteAt([]byte{'X'}, int64(ref.Offset)+HeaderSize+int64(len(key))); err != nil {
			t.Fatal(err)
		}
		if _, _, err = v.ReadEntry(key, ref, true); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("corrupt CRC ReadEntry = %v, want ErrInvalidRecord", err)
		}

		// Truncated payload while v.Size retains original extent.
		if err = v.file.Truncate(int64(ref.Offset) + HeaderSize + int64(len(key)) + 16); err != nil {
			t.Fatal(err)
		}
		if _, _, err = v.ReadEntry(key, ref, false); !errors.Is(err, io.EOF) {
			t.Fatalf("short payload ReadEntry = %v, want io.EOF", err)
		}

		// Truncated header while v.Size retains original extent.
		if err = v.file.Truncate(int64(ref.Offset) + 4); err != nil {
			t.Fatal(err)
		}
		if _, _, err = v.ReadEntry(key, ref, false); !errors.Is(err, io.EOF) {
			t.Fatalf("short header ReadEntry = %v, want io.EOF", err)
		}
	})
}

func Test_Log_Views_BoundsAndCorruption(t *testing.T) {
	var (
		v     = openTestLog(t)
		key   = []byte("view-key")
		value = bytes.Repeat([]byte{'V'}, 256)
	)

	ref, err := v.Append(key, value)
	if err != nil {
		t.Fatal(err)
	}

	// validateReadBounds failures on ReadMappedView and ReadDirectView.
	if _, _, err = v.ReadMappedView(key, Ref{Offset: ref.Offset, Length: InlineLimit}, true); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("ReadMappedView inline length = %v, want ErrInvalidRecord", err)
	}
	if _, _, err = v.ReadDirectView(key, Ref{Offset: v.Size() + 1, Length: ref.Length}, true); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("ReadDirectView out-of-bounds = %v, want ErrInvalidRecord", err)
	}

	// Populate tail block, then test validateMappedRecord failure on cached tail block.
	if _, ok, dirErr := v.ReadDirectView(key, ref, true); dirErr != nil || !ok {
		t.Fatalf("cold ReadDirectView = (%t, %v), want (true, nil)", ok, dirErr)
	}
	if _, ok, dirErr := v.ReadDirectView([]byte("view-bad"), ref, false); !errors.Is(dirErr, ErrInvalidRecord) || ok {
		t.Fatalf("ReadDirectView key mismatch = (%t, %v), want (false, ErrInvalidRecord)", ok, dirErr)
	}

	// Promote to mapped segment and test ReadMappedView / ReadDirectView validation errors.
	padLogTo(t, v, segmentSize)
	if _, ok, mapErr := v.ReadMappedView([]byte("view-bad"), ref, false); !errors.Is(mapErr, ErrInvalidRecord) || ok {
		t.Fatalf("ReadMappedView key mismatch = (%t, %v), want (false, ErrInvalidRecord)", ok, mapErr)
	}
	if _, ok, dirErr := v.ReadDirectView([]byte("view-bad"), ref, false); !errors.Is(dirErr, ErrInvalidRecord) || ok {
		t.Fatalf("ReadDirectView mapped key mismatch = (%t, %v), want (false, ErrInvalidRecord)", ok, dirErr)
	}

	// Corrupt value byte in mapped segment and check verified ReadMappedView/ReadDirectView.
	if _, err = v.file.WriteAt([]byte{'Z'}, int64(ref.Offset)+HeaderSize+int64(len(key))); err != nil {
		t.Fatal(err)
	}
	if _, ok, mapErr := v.ReadMappedView(key, ref, true); !errors.Is(mapErr, ErrInvalidRecord) || ok {
		t.Fatalf("ReadMappedView CRC mismatch = (%t, %v), want (false, ErrInvalidRecord)", ok, mapErr)
	}
	if _, ok, dirErr := v.ReadDirectView(key, ref, true); !errors.Is(dirErr, ErrInvalidRecord) || ok {
		t.Fatalf("ReadDirectView CRC mismatch = (%t, %v), want (false, ErrInvalidRecord)", ok, dirErr)
	}
}

func Test_Log_OpenValueSection_EdgeCases(t *testing.T) {
	t.Run("long key above stack buffer", func(t *testing.T) {
		var (
			v     = openTestLog(t)
			key   = bytes.Repeat([]byte{'K'}, 2500)
			value = bytes.Repeat([]byte{'S'}, 4096)
		)

		ref, err := v.Append(key, value)
		if err != nil {
			t.Fatal(err)
		}

		for _, verify := range []bool{false, true} {
			mapped, sec, secErr := v.OpenValueSection(key, ref, verify)
			if secErr != nil || mapped != nil || sec == nil {
				t.Fatalf("OpenValueSection(verify=%t) = (%v, %v, %v)", verify, mapped != nil, sec != nil, secErr)
			}

			got, readErr := io.ReadAll(sec)
			if readErr != nil || !bytes.Equal(got, value) {
				t.Fatalf("ReadAll(verify=%t) len=%d, err=%v", verify, len(got), readErr)
			}
		}
	})

	t.Run("bounds header key and checksum errors", func(t *testing.T) {
		var (
			v     = openTestLog(t)
			key   = []byte("sec-key")
			value = bytes.Repeat([]byte{'A'}, 40<<10)
		)

		ref, err := v.Append(key, value)
		if err != nil {
			t.Fatal(err)
		}

		// Bounds failure.
		if _, _, err = v.OpenValueSection(key, Ref{Offset: ref.Offset, Length: InlineLimit}, true); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("OpenValueSection inline length = %v, want ErrInvalidRecord", err)
		}

		// Header length mismatch.
		if _, _, err = v.OpenValueSection(key, Ref{Offset: ref.Offset, Length: ref.Length - 1}, true); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("OpenValueSection length mismatch = %v, want ErrInvalidRecord", err)
		}

		// Key content mismatch on disk.
		var altKey = []byte("sec-bad")
		if _, err = v.file.WriteAt(altKey, int64(ref.Offset)+HeaderSize); err != nil {
			t.Fatal(err)
		}
		if _, _, err = v.OpenValueSection(key, ref, false); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("OpenValueSection key mismatch = %v, want ErrInvalidRecord", err)
		}
		// Restore valid key.
		if _, err = v.file.WriteAt(key, int64(ref.Offset)+HeaderSize); err != nil {
			t.Fatal(err)
		}

		// Multi-chunk checksum mismatch (> 32 KiB buffer in verifySectionChecksum).
		if _, err = v.file.WriteAt([]byte{'B'}, int64(ref.Offset)+HeaderSize+int64(len(key))+35000); err != nil {
			t.Fatal(err)
		}
		if _, _, err = v.OpenValueSection(key, ref, true); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("OpenValueSection CRC mismatch = %v, want ErrInvalidRecord", err)
		}

		// Short value payload during verifySectionChecksum.
		if err = v.file.Truncate(int64(ref.Offset) + HeaderSize + int64(len(key)) + 100); err != nil {
			t.Fatal(err)
		}
		if _, _, err = v.OpenValueSection(key, ref, true); !errors.Is(err, io.EOF) || !strings.Contains(err.Error(), "read value payload") {
			t.Fatalf("OpenValueSection short payload = %v, want wrapped io.EOF", err)
		}

		// Short key read.
		if err = v.file.Truncate(int64(ref.Offset) + HeaderSize + 2); err != nil {
			t.Fatal(err)
		}
		if _, _, err = v.OpenValueSection(key, ref, false); !errors.Is(err, io.EOF) || !strings.Contains(err.Error(), "read value payload") {
			t.Fatalf("OpenValueSection short key = %v, want wrapped io.EOF", err)
		}

		// Short header read.
		if err = v.file.Truncate(int64(ref.Offset) + 4); err != nil {
			t.Fatal(err)
		}
		if _, _, err = v.OpenValueSection(key, ref, false); !errors.Is(err, io.EOF) || !strings.Contains(err.Error(), "read value header") {
			t.Fatalf("OpenValueSection short header = %v, want wrapped io.EOF", err)
		}
	})
}

func Test_Log_readPayloadInto_EdgeCases(t *testing.T) {
	type testcase struct {
		name      string
		padTo     uint64
		valueSize int
	}

	var tests = []testcase{
		{
			name:      "small cross-block record",
			padTo:     tailBlockSize - 20,
			valueSize: 128,
		},
		{
			name:      "large uncached record",
			padTo:     0,
			valueSize: tailBlockSize + 512,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				v       = openTestLog(t)
				key     = []byte("rpi-key")
				value   = bytes.Repeat([]byte{'R'}, tt.valueSize)
				scratch []byte
			)

			if tt.padTo > 0 {
				padLogTo(t, v, tt.padTo)
			}

			ref, err := v.Append(key, value)
			if err != nil {
				t.Fatal(err)
			}

			// Valid ReadView unverified and verified.
			for _, verify := range []bool{false, true} {
				got, viewErr := v.ReadView(key, ref, &scratch, verify)
				if viewErr != nil || !bytes.Equal(got, value) {
					t.Fatalf("ReadView(verify=%t) err=%v, len=%d", verify, viewErr, len(got))
				}
			}

			// Header mismatch.
			if _, err = v.ReadView(key, Ref{Offset: ref.Offset, Length: ref.Length - 1}, &scratch, false); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("header mismatch ReadView = %v, want ErrInvalidRecord", err)
			}

			// Corrupt key content on disk (CRC fails when verified, key check fails when unverified).
			var keyOff = int64(ref.Offset) + HeaderSize
			if _, err = v.file.WriteAt([]byte{'X'}, keyOff); err != nil {
				t.Fatal(err)
			}
			if _, err = v.ReadView(key, ref, &scratch, true); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("corrupt key verified ReadView = %v, want ErrInvalidRecord", err)
			}
			if _, err = v.ReadView(key, ref, &scratch, false); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("corrupt key unverified ReadView = %v, want ErrInvalidRecord", err)
			}

			// Short payload read.
			if err = v.file.Truncate(int64(ref.Offset) + HeaderSize + int64(len(key)) + 16); err != nil {
				t.Fatal(err)
			}
			if _, err = v.ReadView(key, ref, &scratch, false); !errors.Is(err, io.EOF) || !strings.Contains(err.Error(), "read value payload") {
				t.Fatalf("short payload ReadView = %v, want wrapped io.EOF", err)
			}

			// Short header read.
			if err = v.file.Truncate(int64(ref.Offset) + 4); err != nil {
				t.Fatal(err)
			}
			if _, err = v.ReadView(key, ref, &scratch, false); !errors.Is(err, io.EOF) || !strings.Contains(err.Error(), "read value header") {
				t.Fatalf("short header ReadView = %v, want wrapped io.EOF", err)
			}
		})
	}
}
