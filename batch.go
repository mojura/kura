package kura

import (
	"slices"

	"github.com/mojura/enkodo"
	"github.com/mojura/kura/internal/tree"
)

type batchEntry struct {
	keyOff int
	keyLen int
	valOff int
	valLen int
	remove bool
}

// NewBatch constructs an empty Batch ready for Put and Delete operations.
func NewBatch() (b *Batch) {
	return &Batch{}
}

// Batch collects Put and Delete operations to commit atomically in a single
// Store.Apply call. A Batch is not safe for concurrent use and may be reused
// after Apply returns by calling Reset.
type Batch struct {
	entries []batchEntry
	buf     []byte
	muts    []tree.Mutation
}

// Bucket returns a BatchBucket scoped to the provided path segments.
func (b *Batch) Bucket(name ...string) (bb *BatchBucket) {
	return newBatchBucket(b, nil, name...)
}

// Put appends a key/value write to the batch, copying both slices into the
// batch's internal buffer.
func (b *Batch) Put(key, value []byte) {
	b.putPrefixed(rootBucketPrefix, key, value)
}

// PutValue encodes val with enkodo and appends a key/value write to the batch.
// It returns ErrNilValue if val is nil.
func (b *Batch) PutValue(key []byte, val enkodo.Encodee) (err error) {
	if val == nil {
		return ErrNilValue
	}
	if b == nil {
		return nil
	}

	var w = getEnkodoWriter()
	defer putEnkodoWriter(w)

	if err = w.Encode(val); err != nil {
		return err
	}

	b.putPrefixed(rootBucketPrefix, key, w.Bytes())
	return nil
}

// Delete appends a key removal to the batch, copying key into the batch's
// internal buffer.
func (b *Batch) Delete(key []byte) {
	b.deletePrefixed(rootBucketPrefix, key)
}

func (b *Batch) putPrefixed(prefix, key, value []byte) {
	var (
		keyOff = len(b.buf)
		valOff int
	)

	b.buf = append(b.buf, prefix...)
	b.buf = append(b.buf, key...)
	valOff = len(b.buf)
	b.buf = append(b.buf, value...)
	b.entries = append(b.entries, batchEntry{
		keyOff: keyOff,
		keyLen: len(prefix) + len(key),
		valOff: valOff,
		valLen: len(value),
	})
}

func (b *Batch) deletePrefixed(prefix, key []byte) {
	var keyOff = len(b.buf)
	b.buf = append(b.buf, prefix...)
	b.buf = append(b.buf, key...)
	b.entries = append(b.entries, batchEntry{
		keyOff: keyOff,
		keyLen: len(prefix) + len(key),
		remove: true,
	})
}

// Len returns the number of queued operations in the batch.
func (b *Batch) Len() (count int) {
	return len(b.entries)
}

// Reset clears all queued operations while retaining allocated capacity for
// reuse.
func (b *Batch) Reset() {
	b.entries = b.entries[:0]
	b.buf = b.buf[:0]
	clear(b.muts)
	b.muts = b.muts[:0]
}

func (b *Batch) validate() (err error) {
	for _, e := range b.entries {
		switch e.remove {
		case true:
			if e.keyLen > tree.MaxKeySize {
				return ErrKeyTooLarge
			}
		default:
			if err = validatePutSizes(e.keyLen, e.valLen); err != nil {
				return err
			}
		}
	}

	return nil
}

func (b *Batch) mutations() (muts []tree.Mutation) {
	b.muts = slices.Grow(b.muts[:0], len(b.entries))[:0]
	for _, e := range b.entries {
		var m = tree.Mutation{
			Key:    b.buf[e.keyOff : e.keyOff+e.keyLen : e.keyOff+e.keyLen],
			Remove: e.remove,
		}
		if !e.remove {
			m.Value = b.buf[e.valOff : e.valOff+e.valLen : e.valOff+e.valLen]
		}
		b.muts = append(b.muts, m)
	}

	return b.muts
}
