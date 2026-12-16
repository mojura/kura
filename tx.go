package kura

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/mojura/enkodo"
	"github.com/mojura/kura/internal/tree"
)

func newTx(store *Store, view *snapshot, shard uint32, writable bool) (out *Tx) {
	var tx Tx
	tx.store = store
	tx.view = view
	tx.shard = shard
	tx.writable = writable
	return &tx
}

// Tx is a consistent transaction over a Store. Read-only transactions created
// by Store.View pin one committed snapshot without blocking writers. Read-write
// transactions created by Store.Update buffer writes with read-your-own-writes
// visibility and commit atomically when the callback returns nil. A Tx is not
// safe for concurrent use and must not be used after its callback returns.
type Tx struct {
	store    *Store
	view     *snapshot
	shard    uint32
	writable bool
	closed   bool
	pending  map[string]txEntry
}

// Writable reports whether the transaction permits mutations.
func (tx *Tx) Writable() (writable bool) {
	if tx == nil || tx.closed {
		return false
	}

	return tx.writable
}

// Bucket returns a collision-safe keyspace view scoped to the provided path
// segments within the transaction.
func (tx *Tx) Bucket(name ...string) (b *TxBucket) {
	return newTxBucket(tx, nil, name...)
}

// Get returns a caller-owned copy of the value for key in the root keyspace.
// In a writable transaction, buffered writes and deletes are visible. It
// returns ErrNotFound when the key is absent or ErrTxClosed after the
// transaction ends.
func (tx *Tx) Get(key []byte) (value []byte, err error) {
	var stackBuf [bucketKeyStackSize]byte
	return tx.getRaw(joinPrefix(&stackBuf, rootBucketPrefix, key))
}

// GetValue reads the value for key in the root keyspace and decodes it into dst
// using enkodo without copying the raw value slice. It returns ErrTxClosed
// after the transaction ends, ErrNilValue if dst is nil, or ErrNotFound when
// the key is absent.
func (tx *Tx) GetValue(key []byte, dst enkodo.Decodee) (err error) {
	if tx == nil || tx.closed {
		return ErrTxClosed
	}
	if dst == nil {
		return ErrNilValue
	}

	var stackBuf [bucketKeyStackSize]byte
	return tx.viewRaw(joinPrefix(&stackBuf, rootBucketPrefix, key), func(raw []byte) error {
		return enkodo.Unmarshal(raw, dst)
	})
}

// Read invokes fn with a scoped io.ReadSeeker over the value for key in the
// root keyspace. The reader is invalidated before Read returns. It returns
// ErrTxClosed after the transaction ends or ErrNotFound when the key is absent.
func (tx *Tx) Read(key []byte, fn func(r io.ReadSeeker) error) (err error) {
	var stackBuf [bucketKeyStackSize]byte
	return tx.readRaw(joinPrefix(&stackBuf, rootBucketPrefix, key), fn)
}

// Put buffers a value write under key in the root keyspace, replacing any
// existing entry. It returns ErrTxClosed after the transaction ends or
// ErrTxNotWritable on a read-only transaction.
func (tx *Tx) Put(key, value []byte) (err error) {
	return tx.putPrefixed(rootBucketPrefix, key, value)
}

// PutValue encodes val with enkodo and buffers the resulting bytes under key in
// the root keyspace. It returns ErrTxClosed after the transaction ends,
// ErrTxNotWritable on a read-only transaction, or ErrNilValue if val is nil.
func (tx *Tx) PutValue(key []byte, val enkodo.Encodee) (err error) {
	return tx.putValuePrefixed(rootBucketPrefix, key, val)
}

// Delete buffers removal of key in the root keyspace. Deleting an absent key
// succeeds. It returns ErrTxClosed after the transaction ends or
// ErrTxNotWritable on a read-only transaction.
func (tx *Tx) Delete(key []byte) (err error) {
	return tx.deletePrefixed(rootBucketPrefix, key)
}

// DeleteBucket buffers atomic removal of all keys and nested sub-buckets under
// the provided bucket path segments. Deleting an absent or empty bucket
// succeeds. Calling DeleteBucket with no path segments is a no-op and never
// deletes the root keyspace. It returns ErrTxClosed after the transaction ends
// or ErrTxNotWritable on a read-only transaction.
func (tx *Tx) DeleteBucket(name ...string) (err error) {
	return tx.deleteBucketPrefixed(encodeBucketPrefix(nil, name...))
}

// ForEach invokes fn for each entry in the root keyspace in ascending key
// order, reflecting both the pinned snapshot and any buffered writes in the
// transaction. The key and value slices passed to fn are read-only views valid
// only during the callback; copy them if they must outlive fn. It stops
// immediately and returns the error if fn returns a non-nil error.
func (tx *Tx) ForEach(fn func(key, value []byte) error) (err error) {
	return tx.forEachPrefixed(rootBucketPrefix, fn)
}

// Scan returns an ordered cursor over [start, end) in the root keyspace,
// reflecting both the pinned snapshot and any buffered writes in the
// transaction. A nil bound is unbounded within the root keyspace.
func (tx *Tx) Scan(start, end []byte) (c *Cursor, err error) {
	return tx.scanPrefixed(rootBucketPrefix, start, end)
}

// ScanPrefix returns an ordered cursor over all entries in the root keyspace
// whose key begins with prefix, reflecting both the pinned snapshot and any
// buffered writes in the transaction.
func (tx *Tx) ScanPrefix(prefix []byte) (c *Cursor, err error) {
	return tx.scanKeyPrefix(rootBucketPrefix, prefix)
}

// ScanBuckets invokes fn for each direct non-empty top-level child bucket
// (including buckets that only contain non-empty sub-buckets) in framed key
// order, reflecting both the pinned snapshot and any buffered writes in the
// transaction. It stops immediately and returns the error if fn returns a
// non-nil error.
func (tx *Tx) ScanBuckets(fn func(name string, b *TxBucket) error) (err error) {
	return tx.scanBuckets(rootBucketPrefix, fn)
}

// BucketCursor returns a lazy bidirectional cursor over direct non-empty
// top-level child buckets in lexicographic byte order, reflecting both the
// pinned snapshot and any buffered writes in the transaction.
func (tx *Tx) BucketCursor() (c *BucketCursor, err error) {
	return tx.bucketCursor(rootBucketPrefix)
}

// HasBuckets reports whether the root keyspace contains at least one direct
// non-empty top-level child bucket (including buckets that only contain
// non-empty sub-buckets), reflecting both the pinned snapshot and any buffered
// writes in the transaction.
func (tx *Tx) HasBuckets() (has bool, err error) {
	return tx.hasBuckets(rootBucketPrefix)
}

func (tx *Tx) getRaw(key []byte) (value []byte, err error) {
	if tx == nil || tx.closed {
		return nil, ErrTxClosed
	}
	if entry, ok := tx.pending[string(key)]; ok {
		if entry.remove {
			return nil, ErrNotFound
		}

		var out = make([]byte, len(entry.value))
		copy(out, entry.value)
		return out, nil
	}

	return tx.view.get(key, tx.store.verifyValueChecksum)
}

func (tx *Tx) viewRaw(key []byte, fn func(val []byte) error) (err error) {
	if tx == nil || tx.closed {
		return ErrTxClosed
	}
	if entry, ok := tx.pending[string(key)]; ok {
		if entry.remove {
			return ErrNotFound
		}

		return fn(entry.value[:len(entry.value):len(entry.value)])
	}

	return tx.store.viewSnapshot(tx.view, key, fn)
}

func (tx *Tx) readRaw(key []byte, fn func(r io.ReadSeeker) error) (err error) {
	if tx == nil || tx.closed {
		return ErrTxClosed
	}
	if entry, ok := tx.pending[string(key)]; ok {
		if entry.remove {
			return ErrNotFound
		}

		var reader = newBytesScopedReader(entry.value[:len(entry.value):len(entry.value)])
		defer reader.invalidate()
		return fn(reader)
	}

	return tx.store.readSnapshot(tx.view, key, fn)
}

func (tx *Tx) putPrefixed(prefix, key, value []byte) (err error) {
	if tx == nil || tx.closed {
		return ErrTxClosed
	}
	if !tx.writable {
		return ErrTxNotWritable
	}
	if err = validatePutSizes(len(prefix)+len(key), len(value)); err != nil {
		return err
	}

	if tx.pending == nil {
		tx.pending = make(map[string]txEntry)
	}

	var (
		stackBuf [bucketKeyStackSize]byte
		rawKey   = joinPrefix(&stackBuf, prefix, key)
		valCopy  = make([]byte, len(value))
	)

	copy(valCopy, value)
	tx.pending[string(rawKey)] = txEntry{value: valCopy}
	return nil
}

func (tx *Tx) putValuePrefixed(prefix, key []byte, val enkodo.Encodee) (err error) {
	if tx == nil || tx.closed {
		return ErrTxClosed
	}
	if !tx.writable {
		return ErrTxNotWritable
	}
	if val == nil {
		return ErrNilValue
	}

	var w = getEnkodoWriter()
	defer putEnkodoWriter(w)

	if err = w.Encode(val); err != nil {
		return err
	}

	return tx.putPrefixed(prefix, key, w.Bytes())
}

func (tx *Tx) deletePrefixed(prefix, key []byte) (err error) {
	if tx == nil || tx.closed {
		return ErrTxClosed
	}
	if !tx.writable {
		return ErrTxNotWritable
	}
	if len(prefix)+len(key) > tree.MaxKeySize {
		return ErrKeyTooLarge
	}

	if tx.pending == nil {
		tx.pending = make(map[string]txEntry)
	}

	var (
		stackBuf [bucketKeyStackSize]byte
		rawKey   = joinPrefix(&stackBuf, prefix, key)
	)

	tx.pending[string(rawKey)] = txEntry{remove: true}
	return nil
}

func (tx *Tx) scanPrefixed(prefix, start, end []byte) (c *Cursor, err error) {
	if tx == nil || tx.closed {
		return nil, ErrTxClosed
	}

	var (
		rawStart = frameBucketKey(prefix, start)
		rawEnd   []byte
	)

	switch {
	case end == nil:
		rawEnd = prefixEnd(prefix)
	default:
		rawEnd = frameBucketKey(prefix, end)
	}

	return tx.scanRaw(rawStart, rawEnd, prefix, tx.store.verifyValueChecksum)
}

func (tx *Tx) scanKeyPrefix(prefix, keyPrefix []byte) (c *Cursor, err error) {
	if tx == nil || tx.closed {
		return nil, ErrTxClosed
	}

	var rawStart = frameBucketKey(prefix, keyPrefix)
	return tx.scanRaw(rawStart, prefixEnd(rawStart), prefix, tx.store.verifyValueChecksum)
}

func (tx *Tx) scanRaw(start, end, prefix []byte, verifyChecksum bool) (c *Cursor, err error) {
	if tx == nil || tx.closed {
		return nil, ErrTxClosed
	}

	var overlay []txOverlayEntry
	if len(tx.pending) > 0 {
		overlay = tx.buildOverlay(start, end)
	}

	return newTxCursor(tx, start, end, prefix, overlay, verifyChecksum)
}

func (tx *Tx) scanBuckets(parentPrefix []byte, fn func(name string, b *TxBucket) error) (err error) {
	if tx == nil || tx.closed {
		return ErrTxClosed
	}
	if fn == nil {
		return nil
	}

	var (
		pathLen    = len(parentPrefix) - 1
		childStart = make([]byte, pathLen+1)
	)

	copy(childStart, parentPrefix[:pathLen])
	childStart[pathLen] = bucketSegmentSep

	var (
		childEnd = prefixEnd(childStart)
		c        *Cursor
	)

	if c, err = tx.scanRaw(childStart, childEnd, nil, false); err != nil {
		return err
	}
	defer func() {
		_ = c.Close()
	}()

	var (
		nextSeek []byte
		raw, _   = c.Next()
	)

	for raw != nil {
		var (
			rest       = raw[len(childStart):]
			nameLen, n = binary.Uvarint(rest)
		)

		if n <= 0 || nameLen > uint64(len(rest)-n) {
			return fmt.Errorf("invalid bucket key framing")
		}

		var (
			nameEnd = n + int(nameLen)
			name    = string(rest[n:nameEnd])
			child   = newTxBucket(tx, parentPrefix, name)
		)

		nextSeek = prefixEnd(raw[:len(childStart)+nameEnd])
		if err = fn(name, child); err != nil {
			return err
		}

		raw, _ = c.Seek(nextSeek)
	}

	return c.Err()
}

func (tx *Tx) bucketCursor(parentPrefix []byte) (c *BucketCursor, err error) {
	if tx == nil || tx.closed {
		return nil, ErrTxClosed
	}

	var overlay []txOverlayEntry
	if len(tx.pending) > 0 {
		var childStart, childEnd = bucketChildBounds(parentPrefix)
		overlay = tx.buildOverlay(childStart, childEnd)
	}

	return newTxBucketCursor(tx, parentPrefix, overlay)
}

func (tx *Tx) hasBuckets(parentPrefix []byte) (has bool, err error) {
	if tx == nil || tx.closed {
		return false, ErrTxClosed
	}

	var childStart, childEnd = bucketChildBounds(parentPrefix)
	if len(tx.pending) > 0 {
		var (
			startStr = string(childStart)
			endStr   = string(childEnd)
			hasDel   bool
		)

		for rawKey, entry := range tx.pending {
			if rawKey < startStr || (len(endStr) > 0 && rawKey >= endStr) {
				continue
			}

			if !entry.remove {
				return true, nil
			}

			hasDel = true
		}

		if hasDel {
			var overlay = tx.buildOverlay(childStart, childEnd)
			var c *BucketCursor
			if c, err = newTxBucketCursor(tx, parentPrefix, overlay); err != nil {
				return false, err
			}
			defer func() { _ = c.Close() }()

			var raw []byte
			if raw, err = c.firstRawKeyInRange(childStart, childEnd); err != nil {
				return false, err
			}

			return raw != nil, nil
		}
	}

	var it tree.Iterator
	if it, err = tree.MakeIterator(tx.view.generation.read, tx.view.root, childStart); err != nil {
		return false, err
	}

	var (
		entry tree.Entry
		found bool
	)

	if entry, found, err = it.Next(); err != nil || !found {
		return false, err
	}

	if childEnd != nil && bytes.Compare(entry.Key, childEnd) >= 0 {
		return false, nil
	}

	return true, nil
}

func (tx *Tx) deleteBucketPrefixed(prefix []byte) (err error) {
	if tx == nil || tx.closed {
		return ErrTxClosed
	}

	if !tx.writable {
		return ErrTxNotWritable
	}

	if len(prefix) <= 1 {
		return nil
	}

	var (
		subtreePrefix = prefix[:len(prefix)-1]
		subtreeStr    = string(subtreePrefix)
		subtreeEnd    = prefixEnd(subtreePrefix)
	)

	for rawKey := range tx.pending {
		if strings.HasPrefix(rawKey, subtreeStr) {
			delete(tx.pending, rawKey)
		}
	}

	var it tree.Iterator
	if it, err = tree.MakeIterator(tx.view.generation.read, tx.view.root, subtreePrefix); err != nil {
		return err
	}

	for {
		var (
			entry tree.Entry
			found bool
		)

		if entry, found, err = it.Next(); err != nil {
			return err
		}

		if !found || (subtreeEnd != nil && bytes.Compare(entry.Key, subtreeEnd) >= 0) {
			break
		}

		if tx.pending == nil {
			tx.pending = make(map[string]txEntry)
		}

		tx.pending[string(entry.Key)] = txEntry{remove: true}
	}

	return nil
}

func (tx *Tx) forEachPrefixed(prefix []byte, fn func(key, value []byte) error) (err error) {
	if tx == nil || tx.closed {
		return ErrTxClosed
	}

	if fn == nil {
		return nil
	}

	var c *Cursor
	if c, err = tx.scanPrefixed(prefix, nil, nil); err != nil {
		return err
	}
	defer func() { _ = c.Close() }()

	for k, v := c.Next(); k != nil; k, v = c.Next() {
		if err = fn(k, v); err != nil {
			return err
		}
	}

	return c.Err()
}

func (tx *Tx) buildOverlay(minKey, end []byte) (overlay []txOverlayEntry) {
	for rawKey, entry := range tx.pending {
		var k = []byte(rawKey)
		if len(minKey) > 0 && bytes.Compare(k, minKey) < 0 {
			continue
		}
		if end != nil && bytes.Compare(k, end) >= 0 {
			continue
		}

		overlay = append(overlay, txOverlayEntry{
			key:    k,
			value:  entry.value,
			remove: entry.remove,
		})
	}

	slices.SortFunc(overlay, func(a, b txOverlayEntry) int {
		return bytes.Compare(a.key, b.key)
	})
	return overlay
}

func (tx *Tx) mutations() (muts []tree.Mutation) {
	if len(tx.pending) == 0 {
		return nil
	}

	muts = make([]tree.Mutation, 0, len(tx.pending))
	for rawKey, entry := range tx.pending {
		var m = tree.Mutation{
			Key:    []byte(rawKey),
			Remove: entry.remove,
		}
		if !entry.remove {
			m.Value = entry.value
		}

		muts = append(muts, m)
	}

	slices.SortFunc(muts, func(a, b tree.Mutation) int {
		return bytes.Compare(a.Key, b.Key)
	})
	return muts
}

func (tx *Tx) close() (err error) {
	if tx.closed {
		return nil
	}

	tx.closed = true
	tx.pending = nil
	if tx.view != nil {
		err = tx.view.epoch.release(tx.shard, tx.view.epochTag)
		tx.view = nil
	}

	return err
}
