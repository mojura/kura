package valuelog

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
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
		binary.LittleEndian.Uint32(record[:4]) != crc32.ChecksumIEEE(record[4:]) ||
		binary.LittleEndian.Uint16(record[4:6]) != uint16(len(key)) ||
		binary.LittleEndian.Uint32(record[6:10]) != uint32(len(value)) ||
		!bytes.Equal(record[10:13], key) || !bytes.Equal(record[13:], value) {
		t.Fatalf("unexpected value log record of %d bytes", len(record))
	}
	got, err := v.Read(key, ref)
	if err != nil || !bytes.Equal(got, value) {
		t.Fatalf("read returned %d bytes and error %v", len(got), err)
	}
	if _, err = v.Read([]byte("bad"), ref); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("mismatched key returned %v", err)
	}
	if _, err = v.Read(key, Ref{Offset: 8, Length: ref.Length}); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("out-of-bounds reference returned %v", err)
	}
	if _, err = v.Read(key, Ref{Offset: ref.Offset, Length: ref.Length - 1}); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("mismatched header length returned %v", err)
	}
	if _, err = v.file.WriteAt([]byte{0xff}, HeaderSize+int64(len(key))); err != nil {
		t.Fatal(err)
	}
	if _, err = v.Read(key, ref); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("bad CRC returned %v", err)
	}
	if err = v.file.Truncate(int64(v.Size()) - 1); err != nil {
		t.Fatal(err)
	}
	if got, err = v.Read(key, ref); got != nil || !errors.Is(err, io.EOF) {
		t.Fatalf("truncated payload returned %q, %v", got, err)
	}
}
