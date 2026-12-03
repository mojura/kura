package valuelog

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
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
	if _, err = v.Read(key, ref, true); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("bad CRC returned %v", err)
	}
	if err = v.file.Truncate(int64(v.Size()) - 1); err != nil {
		t.Fatal(err)
	}
	if got, err = v.Read(key, ref, true); got != nil || !errors.Is(err, io.EOF) {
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
				v     = openTestLog(t)
				key   = []byte("key")
				value = bytes.Repeat([]byte{'v'}, size.valueLength)
			)

			ref, err := v.Append(key, value)
			if err != nil {
				t.Fatal(err)
			}

			// Corrupt value payload: detected when verifying, skipped when unverified.
			var valueOffset = int64(ref.Offset) + HeaderSize + int64(len(key))
			if _, err = v.file.WriteAt([]byte{'x'}, valueOffset); err != nil {
				t.Fatal(err)
			}
			if _, err = v.Read(key, ref, true); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("verified read of corrupted value returned %v, want ErrInvalidRecord", err)
			}
			got, err := v.Read(key, ref, false)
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
			if _, err = v.Read(key, ref, true); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("verified read of IEEE checksum returned %v, want ErrInvalidRecord", err)
			}
			if got, err = v.Read(key, ref, false); err != nil || !bytes.Equal(got, value) {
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
			if _, err = v.Read(key, ref, false); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("unverified read of corrupted key returned %v, want ErrInvalidRecord", err)
			}
			if _, err = v.Read(key, ref, true); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("verified read of corrupted key returned %v, want ErrInvalidRecord", err)
			}

			// Restore key byte, then corrupt header length: both modes must reject.
			if _, err = v.file.WriteAt(key[:1], keyOffset); err != nil {
				t.Fatal(err)
			}
			if _, err = v.file.WriteAt([]byte{0xff}, int64(ref.Offset)+6); err != nil {
				t.Fatal(err)
			}
			if _, err = v.Read(key, ref, false); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("unverified read of corrupted header returned %v, want ErrInvalidRecord", err)
			}
			if _, err = v.Read(key, ref, true); !errors.Is(err, ErrInvalidRecord) {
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
