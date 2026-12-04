package kura

import (
	"io"

	"github.com/mojura/enkodo"
	"github.com/mojura/kura/internal/tree"
)

func newBucket(store *Store, base []byte, name ...string) (b *Bucket) {
	return &Bucket{
		store:  store,
		prefix: encodeBucketPrefix(base, name...),
	}
}

// Bucket is a lightweight, collision-safe keyspace view backed by a Store.
// Its methods are safe for concurrent use.
type Bucket struct {
	store  *Store
	prefix []byte
}

// Bucket returns a nested Bucket under b for the provided path segments.
func (b *Bucket) Bucket(name ...string) (sub *Bucket) {
	if b == nil {
		return newBucket(nil, nil, name...)
	}

	return newBucket(b.store, b.prefix, name...)
}

// Put commits a value under key in the bucket, replacing any existing entry.
func (b *Bucket) Put(key, value []byte) (err error) {
	if b == nil || b.store == nil {
		return ErrClosed
	}
	if err = validatePutSizes(len(b.prefix)+len(key), len(value)); err != nil {
		return err
	}

	return b.store.Put(frameBucketKey(b.prefix, key), value)
}

// PutValue encodes val with enkodo and commits the resulting bytes under key in
// the bucket. It returns ErrClosed if the bucket has no backing store or
// ErrNilValue if val is nil.
func (b *Bucket) PutValue(key []byte, val enkodo.Encodee) (err error) {
	if b == nil || b.store == nil {
		return ErrClosed
	}
	if val == nil {
		return ErrNilValue
	}

	var w = getEnkodoWriter()
	defer putEnkodoWriter(w)

	if err = w.Encode(val); err != nil {
		return err
	}

	return b.Put(key, w.Bytes())
}

// Get returns a caller-owned copy of the value for key in the bucket.
// It returns ErrNotFound when the key is absent.
func (b *Bucket) Get(key []byte) (val []byte, err error) {
	if b == nil || b.store == nil {
		return nil, ErrClosed
	}

	var stackBuf [bucketKeyStackSize]byte
	return b.store.Get(joinPrefix(&stackBuf, b.prefix, key))
}

// GetValue reads the value for key in the bucket and decodes it into dst using
// enkodo without copying the raw value slice. It returns ErrClosed if the
// bucket has no backing store, ErrNilValue if dst is nil, or ErrNotFound when
// the key is absent.
func (b *Bucket) GetValue(key []byte, dst enkodo.Decodee) (err error) {
	if b == nil || b.store == nil {
		return ErrClosed
	}
	if dst == nil {
		return ErrNilValue
	}

	return b.View(key, func(raw []byte) error {
		return enkodo.Unmarshal(raw, dst)
	})
}

// Delete removes key from the bucket if present.
func (b *Bucket) Delete(key []byte) (err error) {
	if b == nil || b.store == nil {
		return ErrClosed
	}
	if len(b.prefix)+len(key) > tree.MaxKeySize {
		return ErrKeyTooLarge
	}

	return b.store.Delete(frameBucketKey(b.prefix, key))
}

// View invokes fn with a read-only view of the value for key in the bucket.
// The slice passed to fn is valid only for the duration of fn and must not be
// modified or retained after fn returns. It returns ErrNotFound when absent.
func (b *Bucket) View(key []byte, fn func([]byte) error) (err error) {
	if b == nil || b.store == nil {
		return ErrClosed
	}

	var stackBuf [bucketKeyStackSize]byte
	return b.store.View(joinPrefix(&stackBuf, b.prefix, key), fn)
}

// Read invokes fn with a scoped io.ReadSeeker over the value for key in the
// bucket. The reader is invalidated before Read returns. It returns ErrNotFound
// when the key is absent.
func (b *Bucket) Read(key []byte, fn func(io.ReadSeeker) error) (err error) {
	if b == nil || b.store == nil {
		return ErrClosed
	}

	var stackBuf [bucketKeyStackSize]byte
	return b.store.Read(joinPrefix(&stackBuf, b.prefix, key), fn)
}

// Scan captures the current snapshot and returns an ordered iterator over
// [start, end) within the bucket. A nil bound is unbounded within the bucket.
// Close the iterator if stopping early.
func (b *Bucket) Scan(start, end []byte) (it *Iterator, err error) {
	if b == nil || b.store == nil {
		return nil, ErrClosed
	}

	var (
		rawStart = frameBucketKey(b.prefix, start)
		rawEnd   []byte
	)

	switch {
	case end == nil:
		rawEnd = prefixEnd(b.prefix)
	default:
		rawEnd = frameBucketKey(b.prefix, end)
	}

	return b.store.scanPrefixed(rawStart, rawEnd, b.prefix, b.store.verifyValueChecksum)
}

// ScanPrefix captures the current snapshot and returns an ordered iterator over
// all entries in the bucket whose key begins with prefix. Close the iterator
// if stopping early.
func (b *Bucket) ScanPrefix(prefix []byte) (it *Iterator, err error) {
	if b == nil || b.store == nil {
		return nil, ErrClosed
	}

	var rawStart = frameBucketKey(b.prefix, prefix)
	return b.store.scanPrefixed(rawStart, prefixEnd(rawStart), b.prefix, b.store.verifyValueChecksum)
}
