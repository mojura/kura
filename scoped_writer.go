package kura

import (
	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

func makeScopedWriter(log *valuelog.Log, key []byte) (w scopedWriter) {
	w.log = log
	w.key = key
	return w
}

// scopedWriter buffers small writes up to valuelog.InlineLimit and transitions
// directly to a valuelog.StreamWriter once the payload exceeds the inline
// threshold. It is invalidated as soon as the Store.Write callback returns.
type scopedWriter struct {
	log    *valuelog.Log
	key    []byte
	stream *valuelog.StreamWriter
	buf    [valuelog.InlineLimit + 1]byte
	n      int
	err    error
	closed bool
}

// Write implements io.Writer, buffering inline writes before streaming to the value log.
func (w *scopedWriter) Write(p []byte) (written int, err error) {
	if w.closed {
		return 0, ErrClosed
	}
	if w.err != nil {
		return 0, w.err
	}
	if len(p) == 0 {
		return 0, nil
	}

	if w.stream != nil {
		written, err = w.stream.Write(p)
		if err != nil {
			w.err = mapStreamWriteErr(err)
			return written, w.err
		}

		return written, nil
	}

	if w.n+len(p) <= valuelog.InlineLimit {
		var copied = copy(w.buf[w.n:], p)
		w.n += copied
		return copied, nil
	}

	if w.stream, err = w.log.BeginStream(w.key); err != nil {
		w.err = mapStreamWriteErr(err)
		return 0, w.err
	}
	if w.n > 0 {
		if _, err = w.stream.Write(w.buf[:w.n]); err != nil {
			w.err = mapStreamWriteErr(err)
			return 0, w.err
		}
		w.n = 0
	}

	written, err = w.stream.Write(p)
	if err != nil {
		w.err = mapStreamWriteErr(err)
		return written, w.err
	}

	return written, nil
}

func (w *scopedWriter) invalidate() {
	w.closed = true
}

func (w *scopedWriter) finish() (mut tree.Mutation, err error) {
	if w.err != nil {
		return mut, w.err
	}

	switch w.stream {
	case nil:
		return tree.Mutation{Key: w.key, Value: w.buf[:w.n]}, nil
	default:
		var ref valuelog.Ref
		if ref, err = w.stream.Commit(); err != nil {
			return mut, mapStreamWriteErr(err)
		}

		w.stream = nil
		return tree.Mutation{Key: w.key, Ref: ref, HasRef: true}, nil
	}
}

func (w *scopedWriter) abort() (err error) {
	if w.stream == nil {
		return nil
	}

	err = w.stream.Abort()
	w.stream = nil
	return err
}
