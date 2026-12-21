package kura

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/mojura/kura/internal/valuelog"
)

const (
	bulkRunReadBufferBytes  = 64 << 10
	bulkRunWriteBufferBytes = 256 << 10
	bulkRecordFlagInline    = 0
	bulkRecordFlagExternal  = 1
)

func newBulkRunReader(path string) (out *bulkRunReader, err error) {
	var f *os.File
	if f, err = os.Open(path); err != nil {
		return nil, fmt.Errorf("open bulk sort run %q: %w", path, err)
	}

	var r bulkRunReader
	r.path = path
	r.file = f
	r.buf = bufio.NewReaderSize(f, bulkRunReadBufferBytes)
	return &r, nil
}

type bulkRunReader struct {
	path string
	file *os.File
	buf  *bufio.Reader
	hdr  [23]byte
}

func (r *bulkRunReader) next() (rec bulkRecord, ok bool, err error) {
	if _, err = io.ReadFull(r.buf, r.hdr[:11]); err != nil {
		if errors.Is(err, io.EOF) {
			return rec, false, nil
		}

		return rec, false, fmt.Errorf("read bulk sort run header %q: %w", r.path, err)
	}

	rec.seq = binary.LittleEndian.Uint64(r.hdr[0:8])
	var (
		keyLen = int(binary.LittleEndian.Uint16(r.hdr[8:10]))
		flags  = r.hdr[10]
	)

	switch flags {
	case bulkRecordFlagInline:
		var valLenByte byte
		if valLenByte, err = r.buf.ReadByte(); err != nil {
			return rec, false, fmt.Errorf("read bulk sort run inline length %q: %w", r.path, err)
		}

		rec.key = make([]byte, keyLen)
		if _, err = io.ReadFull(r.buf, rec.key); err != nil {
			return rec, false, fmt.Errorf("read bulk sort run key %q: %w", r.path, err)
		}

		var valLen = int(valLenByte)
		if valLen > 0 {
			rec.value = make([]byte, valLen)
			if _, err = io.ReadFull(r.buf, rec.value); err != nil {
				return rec, false, fmt.Errorf("read bulk sort run value %q: %w", r.path, err)
			}
		}

		return rec, true, nil

	case bulkRecordFlagExternal:
		if _, err = io.ReadFull(r.buf, r.hdr[11:23]); err != nil {
			return rec, false, fmt.Errorf("read bulk sort run ref %q: %w", r.path, err)
		}

		rec.ref = valuelog.Ref{
			Offset: binary.LittleEndian.Uint64(r.hdr[11:19]),
			Length: binary.LittleEndian.Uint32(r.hdr[19:23]),
		}
		rec.key = make([]byte, keyLen)
		if _, err = io.ReadFull(r.buf, rec.key); err != nil {
			return rec, false, fmt.Errorf("read bulk sort run key %q: %w", r.path, err)
		}

		return rec, true, nil

	default:
		return rec, false, fmt.Errorf("invalid bulk sort run record flag %d in %q", flags, r.path)
	}
}

func (r *bulkRunReader) close() (err error) {
	if r == nil || r.file == nil {
		return nil
	}

	err = r.file.Close()
	r.file = nil
	if err != nil {
		return fmt.Errorf("close bulk sort run %q: %w", r.path, err)
	}

	return nil
}
