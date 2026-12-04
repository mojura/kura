package kura

import (
	"bytes"
	"io"
)

func newBytesScopedReader(data []byte) (out *scopedReader) {
	var r scopedReader
	r.bytes.Reset(data)
	return &r
}

func newSectionScopedReader(section *io.SectionReader) (out *scopedReader) {
	var r scopedReader
	r.section = section
	return &r
}

// scopedReader wraps either an in-memory slice or a value-log SectionReader
// for the duration of a Store.Read callback. It is invalidated before the
// pinned generation is released so an escaped reader cannot touch unmapped
// memory or a closed file descriptor.
type scopedReader struct {
	bytes   bytes.Reader
	section *io.SectionReader
	closed  bool
}

// Read implements io.Reader over the pinned value until the callback returns.
func (r *scopedReader) Read(p []byte) (n int, err error) {
	if r.closed {
		return 0, ErrReaderClosed
	}

	switch r.section {
	case nil:
		return r.bytes.Read(p)
	default:
		return r.section.Read(p)
	}
}

// Seek implements io.Seeker over the pinned value until the callback returns.
func (r *scopedReader) Seek(offset int64, whence int) (pos int64, err error) {
	if r.closed {
		return 0, ErrReaderClosed
	}

	switch r.section {
	case nil:
		return r.bytes.Seek(offset, whence)
	default:
		return r.section.Seek(offset, whence)
	}
}

func (r *scopedReader) invalidate() {
	r.closed = true
	r.bytes.Reset(nil)
	r.section = nil
}
