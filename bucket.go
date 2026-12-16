package kura

import (
	"io"

	"github.com/mojura/enkodo"
)

func newBucket(store *Store, base []byte, name ...string) (out *Bucket) {
	var b Bucket
	b.store = store
	b.prefix = encodeBucketPrefix(base, name...)
	return &b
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

	return b.store.putPrefixed(b.prefix, key, value)
}

// Write invokes fn with a scoped io.Writer that streams the value for key in
// the bucket directly into the store, replacing any existing entry. The writer
// is invalidated before Write returns; calling Write on an escaped writer fails
// with ErrClosed. If fn returns an error or panics, no change is committed.
func (b *Bucket) Write(key []byte, fn func(w io.Writer) error) (err error) {
	if b == nil || b.store == nil {
		return ErrClosed
	}

	return b.store.writeStreamPrefixed(b.prefix, key, fn)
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
	return b.store.getRaw(joinPrefix(&stackBuf, b.prefix, key))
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

	var stackBuf [bucketKeyStackSize]byte
	return b.store.viewRaw(joinPrefix(&stackBuf, b.prefix, key), func(raw []byte) error {
		return enkodo.Unmarshal(raw, dst)
	})
}

// Delete removes key from the bucket if present.
func (b *Bucket) Delete(key []byte) (err error) {
	if b == nil || b.store == nil {
		return ErrClosed
	}

	return b.store.deletePrefixed(b.prefix, key)
}

// DeleteBucket atomically removes all keys and nested sub-buckets under the
// target bucket path (b itself when name is empty, or a nested sub-bucket
// under b when name segments are provided), with durability governed by
// Options.SyncMode. Deleting an absent or empty bucket succeeds.
func (b *Bucket) DeleteBucket(name ...string) (err error) {
	if b == nil || b.store == nil {
		return ErrClosed
	}

	return b.store.deleteBucketPrefixed(encodeBucketPrefix(b.prefix, name...))
}

// ForEach invokes fn for each direct entry in the bucket in ascending key
// order from one committed snapshot. The key and value slices passed to fn are
// read-only views valid only during the callback; copy them if they must
// outlive fn. It stops immediately and returns the error if fn returns a
// non-nil error.
func (b *Bucket) ForEach(fn func(key, value []byte) error) (err error) {
	if b == nil || b.store == nil {
		return ErrClosed
	}

	return b.store.forEachPrefixed(b.prefix, fn)
}

// Read invokes fn with a scoped io.ReadSeeker over the value for key in the
// bucket. The reader is invalidated before Read returns. It returns ErrNotFound
// when the key is absent.
func (b *Bucket) Read(key []byte, fn func(io.ReadSeeker) error) (err error) {
	if b == nil || b.store == nil {
		return ErrClosed
	}

	var stackBuf [bucketKeyStackSize]byte
	return b.store.readRaw(joinPrefix(&stackBuf, b.prefix, key), fn)
}

// Scan captures the current snapshot and returns an ordered cursor over
// [start, end) within the bucket. A nil bound is unbounded within the bucket.
// Close the cursor if stopping early.
func (b *Bucket) Scan(start, end []byte) (c *Cursor, err error) {
	if b == nil || b.store == nil {
		return nil, ErrClosed
	}

	return b.store.scanPrefixed(b.prefix, start, end)
}

// ScanPrefix captures the current snapshot and returns an ordered cursor over
// all entries in the bucket whose key begins with prefix. Close the cursor
// if stopping early.
func (b *Bucket) ScanPrefix(prefix []byte) (c *Cursor, err error) {
	if b == nil || b.store == nil {
		return nil, ErrClosed
	}

	return b.store.scanKeyPrefix(b.prefix, prefix)
}

// ScanBuckets invokes fn for each direct non-empty child bucket under b
// (including buckets that only contain non-empty sub-buckets) in framed key
// order from one committed snapshot. It skips bucket contents via O(log N)
// seeks and stops immediately, returning the error, if fn returns a non-nil
// error.
func (b *Bucket) ScanBuckets(fn func(name string, b *Bucket) error) (err error) {
	if b == nil || b.store == nil {
		return ErrClosed
	}

	return b.store.scanBuckets(b.prefix, fn)
}

// BucketCursor captures the current snapshot and returns a lazy bidirectional
// cursor over direct non-empty child buckets under b in lexicographic byte
// order. Close the cursor if stopping early.
func (b *Bucket) BucketCursor() (c *BucketCursor, err error) {
	if b == nil || b.store == nil {
		return nil, ErrClosed
	}

	return b.store.bucketCursor(b.prefix)
}

// HasBuckets reports whether b contains at least one direct non-empty child
// bucket (including buckets that only contain non-empty sub-buckets) in one
// committed snapshot.
func (b *Bucket) HasBuckets() (has bool, err error) {
	if b == nil || b.store == nil {
		return false, ErrClosed
	}

	return b.store.hasBuckets(b.prefix)
}
