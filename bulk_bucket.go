package kura

func newBulkBucket(loader *BulkLoader, base []byte, name ...string) (out *BulkBucket) {
	var b BulkBucket
	b.loader = loader
	b.prefix = encodeBucketPrefix(base, name...)
	return &b
}

// BulkBucket scopes BulkLoader writes to a collision-safe bucket keyspace.
// It is valid only for the duration of its parent Store.BulkReplace call.
type BulkBucket struct {
	loader *BulkLoader
	prefix []byte
}

// Bucket returns a nested BulkBucket under b for the provided path segments.
func (b *BulkBucket) Bucket(name ...string) (bkt *BulkBucket) {
	if b == nil {
		return newBulkBucket(nil, nil, name...)
	}

	return newBulkBucket(b.loader, b.prefix, name...)
}

// Put stages a value write under key in the bucket for bulk replacement.
// Empty keys and values are supported. Keys exceeding the maximum framed size
// return ErrKeyTooLarge; values exceeding the supported log record size return
// ErrValueTooLarge. Calling Put after BulkReplace returns yields ErrClosed.
func (b *BulkBucket) Put(key, value []byte) (err error) {
	if b == nil || b.loader == nil || b.loader.closed {
		return ErrClosed
	}

	return b.loader.putPrefixed(b.prefix, key, value)
}
