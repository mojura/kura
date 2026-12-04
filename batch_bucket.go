package kura

import "github.com/mojura/enkodo"

func newBatchBucket(batch *Batch, base []byte, name ...string) (out *BatchBucket) {
	var bb BatchBucket
	bb.batch = batch
	bb.prefix = encodeBucketPrefix(base, name...)
	return &bb
}

// BatchBucket scopes Batch Put and Delete operations to a collision-safe bucket
// keyspace. Operations commit atomically when the parent Batch is passed to
// Store.Apply.
type BatchBucket struct {
	batch  *Batch
	prefix []byte
}

// Bucket returns a nested BatchBucket under bb for the provided path segments.
func (bb *BatchBucket) Bucket(name ...string) (sub *BatchBucket) {
	if bb == nil {
		return newBatchBucket(nil, nil, name...)
	}

	return newBatchBucket(bb.batch, bb.prefix, name...)
}

// Put appends a bucket-scoped key/value write to the underlying Batch.
func (bb *BatchBucket) Put(key, value []byte) {
	if bb == nil || bb.batch == nil {
		return
	}

	bb.batch.putPrefixed(bb.prefix, key, value)
}

// PutValue encodes val with enkodo and appends a bucket-scoped key/value write
// to the underlying Batch. It returns ErrNilValue if val is nil.
func (bb *BatchBucket) PutValue(key []byte, val enkodo.Encodee) (err error) {
	if val == nil {
		return ErrNilValue
	}
	if bb == nil || bb.batch == nil {
		return nil
	}

	var w = getEnkodoWriter()
	defer putEnkodoWriter(w)

	if err = w.Encode(val); err != nil {
		return err
	}

	bb.batch.putPrefixed(bb.prefix, key, w.Bytes())
	return nil
}

// Delete appends a bucket-scoped key removal to the underlying Batch.
func (bb *BatchBucket) Delete(key []byte) {
	if bb == nil || bb.batch == nil {
		return
	}

	bb.batch.deletePrefixed(bb.prefix, key)
}
