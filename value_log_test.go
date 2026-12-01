package kura

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"
)

func Test_valueLog_ReadWrite(t *testing.T) {
	var path = filepath.Join(t.TempDir(), "values.log")
	v, err := newValueLog(path, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := v.close(); err != nil {
			t.Error(err)
		}
	})
	var key = []byte("key")
	var value = bytes.Repeat([]byte{4}, 512)
	ref, err := v.append(key, value)
	if err != nil || ref != (valueRef{length: 512}) {
		t.Fatalf("append returned %+v, %v", ref, err)
	}
	record, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(record) != valueHeaderSize+len(key)+len(value) ||
		binary.LittleEndian.Uint32(record[:4]) != crc32.ChecksumIEEE(record[4:]) ||
		binary.LittleEndian.Uint16(record[4:6]) != uint16(len(key)) ||
		binary.LittleEndian.Uint32(record[6:10]) != uint32(len(value)) ||
		!bytes.Equal(record[10:13], key) || !bytes.Equal(record[13:], value) {
		t.Fatalf("unexpected value log record of %d bytes", len(record))
	}
	got, err := v.read(key, ref)
	if err != nil || !bytes.Equal(got, value) {
		t.Fatalf("read returned %d bytes and error %v", len(got), err)
	}
	if _, err = v.read([]byte("bad"), ref); !errors.Is(err, errInvalidValueRecord) {
		t.Fatalf("mismatched key returned %v", err)
	}
	if _, err = v.read(key, valueRef{offset: 8, length: ref.length}); !errors.Is(err, errInvalidValueRecord) {
		t.Fatalf("out-of-bounds reference returned %v", err)
	}
	if _, err = v.file.WriteAt([]byte{0xff}, valueHeaderSize+int64(len(key))); err != nil {
		t.Fatal(err)
	}
	if _, err = v.read(key, ref); !errors.Is(err, errInvalidValueRecord) {
		t.Fatalf("bad CRC returned %v", err)
	}
}
