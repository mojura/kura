package kura

import (
	"io"

	"github.com/mojura/enkodo"
)

func newTxBucket(tx *Tx, base []byte, name ...string) (out *TxBucket) {
	var b TxBucket
	b.tx = tx
	b.prefix = encodeBucketPrefix(base, name...)
	return &b
}

// TxBucket is a collision-safe keyspace view scoped to a Tx. It is valid only
// for the duration of its parent transaction.
type TxBucket struct {
	tx     *Tx
	prefix []byte
}

// Bucket returns a nested TxBucket under b for the provided path segments.
func (b *TxBucket) Bucket(name ...string) (sub *TxBucket) {
	if b == nil {
		return newTxBucket(nil, nil, name...)
	}

	return newTxBucket(b.tx, b.prefix, name...)
}

// Get returns a caller-owned copy of the value for key in the bucket. In a
// writable transaction, buffered writes and deletes are visible. It returns
// ErrTxClosed after the transaction ends or ErrNotFound when the key is absent.
func (b *TxBucket) Get(key []byte) (value []byte, err error) {
	if b == nil || b.tx == nil || b.tx.closed {
		return nil, ErrTxClosed
	}

	var stackBuf [bucketKeyStackSize]byte
	return b.tx.getRaw(joinPrefix(&stackBuf, b.prefix, key))
}

// GetValue reads the value for key in the bucket and decodes it into dst using
// enkodo without copying the raw value slice. It returns ErrTxClosed after the
// transaction ends, ErrNilValue if dst is nil, or ErrNotFound when the key is
// absent.
func (b *TxBucket) GetValue(key []byte, dst enkodo.Decodee) (err error) {
	if b == nil || b.tx == nil || b.tx.closed {
		return ErrTxClosed
	}
	if dst == nil {
		return ErrNilValue
	}

	var stackBuf [bucketKeyStackSize]byte
	return b.tx.viewRaw(joinPrefix(&stackBuf, b.prefix, key), func(raw []byte) error {
		return enkodo.Unmarshal(raw, dst)
	})
}

// Read invokes fn with a scoped io.ReadSeeker over the value for key in the
// bucket. The reader is invalidated before Read returns. It returns ErrTxClosed
// after the transaction ends or ErrNotFound when the key is absent.
func (b *TxBucket) Read(key []byte, fn func(r io.ReadSeeker) error) (err error) {
	if b == nil || b.tx == nil || b.tx.closed {
		return ErrTxClosed
	}

	var stackBuf [bucketKeyStackSize]byte
	return b.tx.readRaw(joinPrefix(&stackBuf, b.prefix, key), fn)
}

// Put buffers a value write under key in the bucket, replacing any existing
// entry. It returns ErrTxClosed after the transaction ends or ErrTxNotWritable
// on a read-only transaction.
func (b *TxBucket) Put(key, value []byte) (err error) {
	if b == nil || b.tx == nil || b.tx.closed {
		return ErrTxClosed
	}

	return b.tx.putPrefixed(b.prefix, key, value)
}

// Write streams a value directly into the bucket under key within the writable
// transaction. Values up to 64 bytes are buffered and stored inline; larger
// values stream directly to the value log without buffering the full payload
// in memory. The writer is invalidated before Write returns; calling Write on
// an escaped writer fails with ErrClosed. If fn returns an error or panics, or
// if the transaction rolls back, no change is committed.
func (b *TxBucket) Write(key []byte, fn func(w io.Writer) error) (err error) {
	if b == nil || b.tx == nil || b.tx.closed {
		return ErrTxClosed
	}

	return b.tx.writeStreamPrefixed(b.prefix, key, fn)
}

// PutValue encodes val with enkodo and buffers the resulting bytes under key in
// the bucket. It returns ErrTxClosed after the transaction ends,
// ErrTxNotWritable on a read-only transaction, or ErrNilValue if val is nil.
func (b *TxBucket) PutValue(key []byte, val enkodo.Encodee) (err error) {
	if b == nil || b.tx == nil || b.tx.closed {
		return ErrTxClosed
	}

	return b.tx.putValuePrefixed(b.prefix, key, val)
}

// Delete buffers removal of key in the bucket. Deleting an absent key succeeds.
// It returns ErrTxClosed after the transaction ends or ErrTxNotWritable on a
// read-only transaction.
func (b *TxBucket) Delete(key []byte) (err error) {
	if b == nil || b.tx == nil || b.tx.closed {
		return ErrTxClosed
	}

	return b.tx.deletePrefixed(b.prefix, key)
}

// DeleteBucket buffers atomic removal of all keys and nested sub-buckets under
// the target bucket path (b itself when name is empty, or a nested sub-bucket
// under b when name segments are provided). Deleting an absent or empty bucket
// succeeds. It returns ErrTxClosed after the transaction ends or
// ErrTxNotWritable on a read-only transaction.
func (b *TxBucket) DeleteBucket(name ...string) (err error) {
	if b == nil || b.tx == nil || b.tx.closed {
		return ErrTxClosed
	}

	return b.tx.deleteBucketPrefixed(encodeBucketPrefix(b.prefix, name...))
}

// ForEach invokes fn for each direct entry in the bucket in ascending key
// order, reflecting both the pinned snapshot and any buffered writes in the
// transaction. The key and value slices passed to fn are read-only views valid
// only during the callback; copy them if they must outlive fn. It stops
// immediately and returns the error if fn returns a non-nil error.
func (b *TxBucket) ForEach(fn func(key, value []byte) error) (err error) {
	if b == nil || b.tx == nil || b.tx.closed {
		return ErrTxClosed
	}

	return b.tx.forEachPrefixed(b.prefix, fn)
}

// Scan returns an ordered cursor over [start, end) within the bucket,
// reflecting both the pinned snapshot and any buffered writes in the
// transaction. A nil bound is unbounded within the bucket.
func (b *TxBucket) Scan(start, end []byte) (c *Cursor, err error) {
	if b == nil || b.tx == nil || b.tx.closed {
		return nil, ErrTxClosed
	}

	return b.tx.scanPrefixed(b.prefix, start, end)
}

// ScanPrefix returns an ordered cursor over all entries in the bucket whose
// key begins with prefix, reflecting both the pinned snapshot and any buffered
// writes in the transaction.
func (b *TxBucket) ScanPrefix(prefix []byte) (c *Cursor, err error) {
	if b == nil || b.tx == nil || b.tx.closed {
		return nil, ErrTxClosed
	}

	return b.tx.scanKeyPrefix(b.prefix, prefix)
}

// ScanBuckets invokes fn for each direct non-empty child bucket under b
// (including buckets that only contain non-empty sub-buckets) in framed key
// order, reflecting both the pinned snapshot and any buffered writes in the
// transaction. It stops immediately and returns the error if fn returns a
// non-nil error.
func (b *TxBucket) ScanBuckets(fn func(name string, b *TxBucket) error) (err error) {
	if b == nil || b.tx == nil || b.tx.closed {
		return ErrTxClosed
	}

	return b.tx.scanBuckets(b.prefix, fn)
}

// BucketCursor returns a lazy bidirectional cursor over direct non-empty child
// buckets under b in lexicographic byte order, reflecting both the pinned
// snapshot and any buffered writes in the transaction.
func (b *TxBucket) BucketCursor() (c *BucketCursor, err error) {
	if b == nil || b.tx == nil || b.tx.closed {
		return nil, ErrTxClosed
	}

	return b.tx.bucketCursor(b.prefix)
}

// HasBuckets reports whether b contains at least one direct non-empty child
// bucket (including buckets that only contain non-empty sub-buckets),
// reflecting both the pinned snapshot and any buffered writes in the
// transaction.
func (b *TxBucket) HasBuckets() (has bool, err error) {
	if b == nil || b.tx == nil || b.tx.closed {
		return false, ErrTxClosed
	}

	return b.tx.hasBuckets(b.prefix)
}
