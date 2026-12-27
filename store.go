package kura

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/mojura/enkodo"
	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

const maxPooledScratch = 1 << 20

var (
	// ErrNotFound indicates that a key is absent from the captured snapshot.
	ErrNotFound = errors.New("key not found")
	// ErrAutoCompactDeferred indicates a declined or no longer necessary automatic attempt.
	ErrAutoCompactDeferred = errors.New("automatic compaction deferred")
	// ErrCompactionUncertain indicates the new manifest was renamed but its sync failed.
	ErrCompactionUncertain = errors.New("compaction publication requires reopen")
	// ErrClosed indicates that the store has been closed.
	ErrClosed = errors.New("store is closed")
	// ErrReaderClosed indicates that a scoped reader was used after Store.Read returned.
	ErrReaderClosed = errors.New("reader is closed")
	// ErrStoreLocked indicates that another store has opened this directory.
	ErrStoreLocked = errors.New("store is locked")
	// ErrKeyTooLarge indicates that a key exceeds the size supported by a page.
	ErrKeyTooLarge = errors.New("key exceeds 1971 bytes")
	// ErrValueTooLarge indicates that a value cannot be encoded in the log.
	ErrValueTooLarge = errors.New("value exceeds the supported log record size")
	// ErrInvalidSyncMode indicates an unrecognized Options.SyncMode value.
	ErrInvalidSyncMode = errors.New("invalid sync mode")
	// ErrNilValue indicates that a nil enkodo value was passed to an encode or decode method.
	ErrNilValue = errors.New("value must not be nil")
	// ErrTxNotWritable indicates a write operation on a read-only transaction.
	ErrTxNotWritable = errors.New("transaction is not writable")
	// ErrTxClosed indicates a transaction was used after its callback returned.
	ErrTxClosed = errors.New("transaction is closed")
	// ErrUnsupportedFormatVersion indicates that an existing store directory uses
	// an incompatible on-disk format version (such as pre-[0x00] root-key framing
	// or a newer format version than this binary supports).
	ErrUnsupportedFormatVersion = errors.New("unsupported store format version")
)

// NewStore opens or creates a store directory under an existing parent using
// default options. One store at a time may open the same directory.
func NewStore(dir string) (out *Store, err error) {
	return NewStoreWithOptions(dir, Options{})
}

// NewStoreWithOptions opens or creates a store directory under an existing
// parent with the provided options. One store at a time may open the same
// directory; concurrent opens return ErrStoreLocked. An unrecognized
// Options.SyncMode returns ErrInvalidSyncMode.
func NewStoreWithOptions(dir string, options Options) (out *Store, err error) {
	if !options.SyncMode.Valid() {
		return nil, ErrInvalidSyncMode
	}

	if dir, err = prepareStoreDirectory(dir); err != nil {
		return nil, err
	}

	var s Store
	s.verifyValueChecksum = options.VerifyValueChecksum
	s.syncMode = options.SyncMode
	s.disableAutoCompact, s.autoCompactMinBytes, s.autoCompactDeadRatio = resolveAutoCompactOptions(options)
	if options.AutoCompactHooks != nil {
		s.autoCompactHooks = *options.AutoCompactHooks
	}
	if s.lock, err = newStoreLock(dir); err != nil {
		return nil, err
	}

	var g *generation
	if g, err = loadGeneration(dir, options.SyncMode); err != nil {
		return nil, errors.Join(err, s.lock.close())
	}

	g.pinnedCount = &s.pinnedGenerations
	s.pinnedGenerations.Add(1)
	s.live.Store(&snapshot{
		generation: g,
		epoch:      g.activeEpoch,
		epochTag:   g.activeEpoch.tag,
		root:       g.index.Metadata().Root,
	})
	s.writer.start(&s)
	s.startAutoCompact()
	return &s, nil
}

// Store is a persistent byte-keyed map. Its methods are safe for concurrent use.
type Store struct {
	live                 atomic.Pointer[snapshot]
	writer               writer
	txMu                 sync.RWMutex
	compactMu            sync.Mutex
	closing              atomic.Bool
	pinnedGenerations    atomic.Int64
	compactions          atomic.Uint64
	lock                 *storeLock
	verifyValueChecksum  bool
	syncMode             SyncMode
	disableAutoCompact   bool
	autoCompactMinBytes  int64
	autoCompactDeadRatio float64
	autoCompactHooks     AutoCompactHooks
	autoCompactCh        chan struct{}
	autoCompactStop      chan struct{}
	autoCompactDone      chan struct{}
	autoCompactOnce      sync.Once
	scratchPool          sync.Pool
	compactHook          func() error
	publishManifestHook  func(dst *generation, manifest string) (bool, error)
}

// Get returns a caller-owned copy of a value from one committed snapshot.
// It returns ErrNotFound when the key is absent.
func (s *Store) Get(key []byte) (value []byte, err error) {
	var stackBuf [bucketKeyStackSize]byte
	return s.getRaw(joinPrefix(&stackBuf, rootBucketPrefix, key))
}

func (s *Store) getRaw(key []byte) (value []byte, err error) {
	var (
		shard = keyShard(key)
		view  *snapshot
	)

	if view, err = s.pin(shard); err != nil {
		return nil, err
	}
	defer func() {
		if releaseErr := view.epoch.release(shard, view.epochTag); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
	}()

	return view.get(key, s.verifyValueChecksum)
}

// View executes fn within a lock-free read-only transaction pinned to a single
// committed snapshot. Any write attempt on tx returns ErrTxNotWritable. The
// transaction is closed before View returns; using tx afterward returns
// ErrTxClosed.
func (s *Store) View(fn func(tx *Tx) error) (err error) {
	if s == nil {
		return ErrClosed
	}
	if fn == nil {
		if s.closing.Load() || s.live.Load() == nil {
			return ErrClosed
		}

		return nil
	}

	var view *snapshot
	if view, err = s.pin(0); err != nil {
		return err
	}

	var tx = newTx(s, view, 0, false)
	defer func() {
		err = errors.Join(err, tx.close())
	}()

	return fn(tx)
}

// Update executes fn within a serializable read-write transaction. Reads inside
// fn observe the snapshot captured at transaction start overlaid with writes
// buffered by fn. If fn returns nil, buffered writes commit atomically; if fn
// returns an error or panics, all buffered writes are discarded. The
// transaction is closed before Update returns; using tx afterward returns
// ErrTxClosed.
func (s *Store) Update(fn func(tx *Tx) error) (err error) {
	if s == nil {
		return ErrClosed
	}

	s.txMu.Lock()
	defer s.txMu.Unlock()

	if s.closing.Load() {
		return ErrClosed
	}
	if fn == nil {
		if s.live.Load() == nil {
			return ErrClosed
		}

		return nil
	}

	var view *snapshot
	if view, err = s.pin(0); err != nil {
		return err
	}

	var tx = newTx(s, view, 0, true)
	defer func() {
		err = errors.Join(err, tx.close())
	}()

	if err = fn(tx); err != nil {
		return err
	}

	var muts, hasRefs = tx.mutations()
	if len(muts) == 0 {
		tx.committed = true
		return nil
	}

	// Superseded stream records are unreachable even if publication fails.
	if tx.orphanedValueBytes != 0 {
		tx.view.generation.deadValueBytes.Add(tx.orphanedValueBytes)
		tx.orphanedValueBytes = 0
	}

	if err = s.commitTx(tx.view.generation, muts, hasRefs); err != nil {
		return err
	}

	tx.committed = true
	return nil
}

func (s *Store) commitTx(srcGen *generation, muts []tree.Mutation, hasRefs bool) (err error) {
	if !hasRefs {
		return s.writeRawUnlocked(muts)
	}

	return s.writer.submit(writeRequest{
		barrier: func() error {
			return s.commitTxBarrier(srcGen, muts)
		},
	})
}

func (s *Store) commitTxBarrier(srcGen *generation, muts []tree.Mutation) (err error) {
	var (
		view   *snapshot
		copied bool
	)

	if view, err = s.writable(); err != nil {
		return err
	}

	if view.generation != srcGen {
		if err = copyCompactionStreamRefs(srcGen.values, view.generation.values, muts); err != nil {
			return err
		}

		copied = true
	}

	if err = s.commit([]writeRequest{{mutations: muts}}); err != nil {
		if copied {
			if dead := mutationRefBytes(muts); dead > 0 {
				view.generation.deadValueBytes.Add(dead)
			}
		}

		return err
	}

	return nil
}

func (s *Store) viewRaw(key []byte, fn func(val []byte) error) (err error) {
	var (
		shard = keyShard(key)
		view  *snapshot
	)

	if view, err = s.pin(shard); err != nil {
		return err
	}
	defer func() {
		if releaseErr := view.epoch.release(shard, view.epochTag); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
	}()

	return s.viewSnapshot(view, key, fn)
}

func (s *Store) viewSnapshot(view *snapshot, key []byte, fn func(val []byte) error) (err error) {
	var entry tree.Entry
	if entry, err = view.lookup(key); err != nil {
		return err
	}

	if entry.Ref.Length == 0 {
		return fn(entry.Value[:len(entry.Value):len(entry.Value)])
	}

	return s.viewValueRef(view.generation.values, entry.Key, entry.Ref, fn)
}

func (s *Store) viewValueRef(values *valuelog.Log, key []byte, ref valuelog.Ref, fn func(val []byte) error) (err error) {
	var (
		val []byte
		ok  bool
	)

	if val, ok, err = values.ReadDirectView(key, ref, s.verifyValueChecksum); err != nil {
		return err
	}

	if ok {
		return fn(val)
	}

	var scratch = s.getScratch()
	defer s.putScratch(scratch)
	if val, err = values.ReadView(key, ref, scratch, s.verifyValueChecksum); err != nil {
		return err
	}

	return fn(val)
}

// Read invokes fn with a scoped io.ReadSeeker over the value for key from one
// committed snapshot. The reader is invalidated before Read returns; calling
// Read or Seek on an escaped reader fails with ErrReaderClosed. It returns
// ErrNotFound when the key is absent.
func (s *Store) Read(key []byte, fn func(r io.ReadSeeker) error) (err error) {
	var stackBuf [bucketKeyStackSize]byte
	return s.readRaw(joinPrefix(&stackBuf, rootBucketPrefix, key), fn)
}

func (s *Store) readRaw(key []byte, fn func(r io.ReadSeeker) error) (err error) {
	var (
		shard = keyShard(key)
		view  *snapshot
	)

	if view, err = s.pin(shard); err != nil {
		return err
	}
	defer func() {
		if releaseErr := view.epoch.release(shard, view.epochTag); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
	}()

	return s.readSnapshot(view, key, fn)
}

func (s *Store) readSnapshot(view *snapshot, key []byte, fn func(r io.ReadSeeker) error) (err error) {
	var entry tree.Entry
	if entry, err = view.lookup(key); err != nil {
		return err
	}

	switch entry.Ref.Length {
	case 0:
		var reader = newBytesScopedReader(entry.Value[:len(entry.Value):len(entry.Value)])
		defer reader.invalidate()
		return fn(reader)
	default:
		return s.readValueRef(view.generation.values, entry.Key, entry.Ref, fn)
	}
}

func (s *Store) readValueRef(values *valuelog.Log, key []byte, ref valuelog.Ref, fn func(r io.ReadSeeker) error) (err error) {
	var (
		mapped  []byte
		section *io.SectionReader
		reader  *scopedReader
	)

	if mapped, section, err = values.OpenValueSection(key, ref, s.verifyValueChecksum); err != nil {
		return err
	}

	switch section {
	case nil:
		reader = newBytesScopedReader(mapped)
	default:
		reader = newSectionScopedReader(section)
	}

	defer reader.invalidate()
	return fn(reader)
}

// Put commits a value, replacing the existing entry for key if present, with
// durability governed by Options.SyncMode. Empty keys and values are supported.
// Keys exceeding the maximum framed size return ErrKeyTooLarge; values
// exceeding the supported log record size return ErrValueTooLarge.
func (s *Store) Put(key, value []byte) (err error) {
	return s.putPrefixed(rootBucketPrefix, key, value)
}

func (s *Store) putPrefixed(prefix, key, value []byte) (err error) {
	if err = validatePutSizes(len(prefix)+len(key), len(value)); err != nil {
		return err
	}

	return s.writeRaw([]tree.Mutation{{Key: frameBucketKey(prefix, key), Value: value}})
}

// Write invokes fn with a scoped io.Writer that streams the value for key
// directly into the store, replacing any existing entry, with durability
// governed by Options.SyncMode. Values up to 64 bytes are buffered and stored
// inline; larger values stream directly to the value log without buffering the
// full payload in memory. The writer is invalidated before Write returns;
// calling Write on an escaped writer fails with ErrClosed. If fn returns an
// error or panics, no change is committed.
func (s *Store) Write(key []byte, fn func(w io.Writer) error) (err error) {
	return s.writeStreamPrefixed(rootBucketPrefix, key, fn)
}

func (s *Store) writeStreamPrefixed(prefix, key []byte, fn func(w io.Writer) error) (err error) {
	if s == nil {
		return ErrClosed
	}
	if len(prefix)+len(key) > tree.MaxKeySize {
		return ErrKeyTooLarge
	}
	if fn == nil {
		if s.closing.Load() || s.live.Load() == nil {
			return ErrClosed
		}

		return nil
	}

	s.txMu.RLock()
	defer s.txMu.RUnlock()

	var (
		framedKey = frameBucketKey(prefix, key)
		panicked  bool
		panicVal  any
	)

	err = s.writer.submit(writeRequest{
		barrier: func() error {
			var (
				view   *snapshot
				runErr error
			)

			if view, runErr = s.writable(); runErr != nil {
				return runErr
			}

			var sw = makeScopedWriter(view.generation.values, framedKey)
			runErr, panicked, panicVal = runStreamCallback(&sw, fn)
			if panicked {
				_ = sw.abort()
				return nil
			}
			if runErr != nil {
				return errors.Join(runErr, sw.abort())
			}

			var mut tree.Mutation
			if mut, runErr = sw.finish(); runErr != nil {
				return errors.Join(runErr, sw.abort())
			}

			return s.commit([]writeRequest{{mutations: []tree.Mutation{mut}}})
		},
	})
	if panicked {
		panic(panicVal)
	}

	return err
}

// PutValue encodes val with enkodo and commits the resulting bytes under key.
// It returns ErrNilValue if val is nil.
func (s *Store) PutValue(key []byte, val enkodo.Encodee) (err error) {
	if val == nil {
		return ErrNilValue
	}

	var w = getEnkodoWriter()
	defer putEnkodoWriter(w)

	if err = w.Encode(val); err != nil {
		return err
	}

	return s.Put(key, w.Bytes())
}

// GetValue reads the value for key and decodes it into dst using enkodo without
// copying the raw value slice. It returns ErrNilValue if dst is nil or
// ErrNotFound when the key is absent.
func (s *Store) GetValue(key []byte, dst enkodo.Decodee) (err error) {
	if dst == nil {
		return ErrNilValue
	}

	var stackBuf [bucketKeyStackSize]byte
	return s.viewRaw(joinPrefix(&stackBuf, rootBucketPrefix, key), func(raw []byte) error {
		return enkodo.Unmarshal(raw, dst)
	})
}

// Delete removes key if present, with durability governed by Options.SyncMode.
// Deleting an absent key succeeds. Keys exceeding the maximum framed size
// return ErrKeyTooLarge.
func (s *Store) Delete(key []byte) (err error) {
	return s.deletePrefixed(rootBucketPrefix, key)
}

func (s *Store) deletePrefixed(prefix, key []byte) (err error) {
	if len(prefix)+len(key) > tree.MaxKeySize {
		return ErrKeyTooLarge
	}

	return s.writeRaw([]tree.Mutation{{Key: frameBucketKey(prefix, key), Remove: true}})
}

// Apply commits all operations in b atomically in a single snapshot, with
// durability governed by Options.SyncMode. All operations are validated before
// any mutation is applied; an invalid key or value returns ErrKeyTooLarge or
// ErrValueTooLarge without modifying the store. A nil or empty batch succeeds
// on an open store and returns ErrClosed on a closed store.
func (s *Store) Apply(b *Batch) (err error) {
	if s.closing.Load() {
		return ErrClosed
	}
	if b == nil || b.Len() == 0 {
		return nil
	}
	if err = b.validate(); err != nil {
		return err
	}

	return s.writeRaw(b.mutations())
}

// Bucket returns a collision-safe keyspace view scoped to the provided path
// segments.
func (s *Store) Bucket(name ...string) (b *Bucket) {
	return newBucket(s, nil, name...)
}

// DeleteBucket atomically removes all keys and nested sub-buckets under the
// provided bucket path segments, with durability governed by Options.SyncMode.
// Deleting an absent or empty bucket succeeds. Calling DeleteBucket with no
// path segments is a no-op and never deletes the root keyspace.
func (s *Store) DeleteBucket(name ...string) (err error) {
	return s.deleteBucketPrefixed(encodeBucketPrefix(nil, name...))
}

func (s *Store) deleteBucketPrefixed(prefix []byte) (err error) {
	if s == nil || s.closing.Load() {
		return ErrClosed
	}

	if len(prefix) <= 1 {
		return nil
	}

	return s.Update(func(tx *Tx) error {
		return tx.deleteBucketPrefixed(prefix)
	})
}

// ForEach invokes fn for each entry in the root keyspace in ascending key
// order from one committed snapshot. The key and value slices passed to fn are
// read-only views valid only during the callback; copy them if they must
// outlive fn. It stops immediately and returns the error if fn returns a
// non-nil error.
func (s *Store) ForEach(fn func(key, value []byte) error) (err error) {
	return s.forEachPrefixed(rootBucketPrefix, fn)
}

func (s *Store) forEachPrefixed(prefix []byte, fn func(key, value []byte) error) (err error) {
	if s == nil || s.live.Load() == nil {
		return ErrClosed
	}

	if fn == nil {
		return nil
	}

	var c *Cursor
	if c, err = s.scanPrefixed(prefix, nil, nil); err != nil {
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

// Scan captures the current snapshot and returns an ordered cursor over
// [start, end) in the root keyspace. A nil bound is unbounded within the root
// keyspace. Close the cursor if stopping early.
func (s *Store) Scan(start, end []byte) (c *Cursor, err error) {
	return s.scanPrefixed(rootBucketPrefix, start, end)
}

// ScanPrefix captures the current snapshot and returns an ordered cursor over
// all entries in the root keyspace whose key begins with prefix. Close the
// cursor if stopping early.
func (s *Store) ScanPrefix(prefix []byte) (c *Cursor, err error) {
	return s.scanKeyPrefix(rootBucketPrefix, prefix)
}

// ScanBuckets invokes fn for each direct non-empty top-level child bucket
// (including buckets that only contain non-empty sub-buckets) in framed key
// order from one committed snapshot. It skips bucket contents via O(log N)
// seeks and stops immediately, returning the error, if fn returns a non-nil
// error.
func (s *Store) ScanBuckets(fn func(name string, b *Bucket) error) (err error) {
	return s.scanBuckets(rootBucketPrefix, fn)
}

// BucketCursor captures the current snapshot and returns a lazy bidirectional
// cursor over direct non-empty top-level child buckets in lexicographic byte
// order. Close the cursor if stopping early.
func (s *Store) BucketCursor() (c *BucketCursor, err error) {
	return s.bucketCursor(rootBucketPrefix)
}

// HasBuckets reports whether the root keyspace contains at least one direct
// non-empty top-level child bucket (including buckets that only contain
// non-empty sub-buckets) in one committed snapshot.
func (s *Store) HasBuckets() (has bool, err error) {
	return s.hasBuckets(rootBucketPrefix)
}

func (s *Store) scanBuckets(parentPrefix []byte, fn func(name string, b *Bucket) error) (err error) {
	if s == nil || s.live.Load() == nil {
		return ErrClosed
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

	if c, err = s.scanRaw(childStart, childEnd, nil, false); err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, c.Close())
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
			child   = newBucket(s, parentPrefix, name)
		)

		nextSeek = prefixEnd(raw[:len(childStart)+nameEnd])
		if err = fn(name, child); err != nil {
			return err
		}

		raw, _ = c.Seek(nextSeek)
	}

	return c.Err()
}

func (s *Store) bucketCursor(parentPrefix []byte) (c *BucketCursor, err error) {
	if s == nil {
		return nil, ErrClosed
	}

	var (
		childStart, _ = bucketChildBounds(parentPrefix)
		shard         = keyShard(childStart)
		view          *snapshot
	)

	if view, err = s.pin(shard); err != nil {
		return nil, err
	}

	return newBucketCursor(view, shard, parentPrefix)
}

func (s *Store) hasBuckets(parentPrefix []byte) (has bool, err error) {
	if s == nil {
		return false, ErrClosed
	}

	var (
		childStart, childEnd = bucketChildBounds(parentPrefix)
		shard                = keyShard(childStart)
		view                 *snapshot
	)

	if view, err = s.pin(shard); err != nil {
		return false, err
	}
	defer func() {
		if releaseErr := view.epoch.release(shard, view.epochTag); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
	}()

	var it tree.Iterator
	if it, err = tree.MakeIterator(view.generation.read, view.root, childStart); err != nil {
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

func (s *Store) scanPrefixed(prefix, start, end []byte) (c *Cursor, err error) {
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

	return s.scanRaw(rawStart, rawEnd, prefix, s.verifyValueChecksum)
}

func (s *Store) scanKeyPrefix(prefix, keyPrefix []byte) (c *Cursor, err error) {
	var rawStart = frameBucketKey(prefix, keyPrefix)
	return s.scanRaw(rawStart, prefixEnd(rawStart), prefix, s.verifyValueChecksum)
}

func (s *Store) scanRaw(start, end, prefix []byte, verifyChecksum bool) (c *Cursor, err error) {
	var shard = keyShard(start)
	if len(start) == 0 {
		shard = keyShard(end)
	}

	var view *snapshot
	if view, err = s.pin(shard); err != nil {
		return nil, err
	}

	return newCursor(view, shard, start, end, prefix, verifyChecksum)
}

// Stats returns a point-in-time snapshot of store size and lifecycle metrics.
// It is lock-free and safe to call concurrently or after Close.
func (s *Store) Stats() (stats Stats) {
	stats.PinnedGenerations = s.pinnedGenerations.Load()
	stats.Compactions = s.compactions.Load()

	var view = s.live.Load()
	if view == nil {
		return stats
	}

	var g = view.generation
	stats.TxID = g.index.TxID()
	stats.IndexBytes = int64(g.index.PageCount()) * disk.PageSize
	stats.ValueLogBytes = int64(g.values.Size())
	stats.FreeIndexBytes = int64(g.index.FreePageCount()) * disk.PageSize
	return stats
}

// BackupToDir writes a consistent, crash-safe snapshot of the store into an
// empty directory without blocking concurrent reads, writes, or compactions.
// BackupToDir verifies value-log checksums unconditionally and syncs the
// backup files with SyncFull regardless of the source store's SyncMode.
func (s *Store) BackupToDir(dstDir string) (err error) {
	var view *snapshot
	if view, err = s.pin(0); err != nil {
		return err
	}

	var c *Cursor
	if c, err = newCursor(view, 0, nil, nil, nil, true); err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, c.Close())
	}()

	if dstDir, err = prepareBackupDirectory(dstDir); err != nil {
		return err
	}

	var (
		dst     *generation
		renamed bool
		done    bool
	)

	defer func() {
		if !done {
			err = errors.Join(err, cleanupBackup(dst, dstDir, renamed))
		}
	}()

	if dst, err = createDetachedGeneration(dstDir, SyncFull); err != nil {
		return err
	}
	if _, err = dst.rebuild(c, nil); err != nil {
		return err
	}
	if renamed, err = dst.publish(); err != nil {
		return err
	}
	if err = dst.retire(); err != nil {
		return err
	}

	done = true
	return nil
}

// BulkReplace replaces the entire store contents with the keys written during
// fn using external merge sort and bottom-up packed B+tree construction.
// On error or panic in fn, the staged generation and temporary files are
// removed and the existing store contents remain untouched.
func (s *Store) BulkReplace(fn func(b *BulkLoader) error) (err error) {
	return s.BulkReplaceWithOptions(BulkOptions{}, fn)
}

// BulkReplaceWithOptions replaces the entire store contents with the keys
// written during fn using external merge sort configured by opts and bottom-up
// packed B+tree construction. On error or panic in fn, the staged generation and
// temporary files are removed and the existing store contents remain untouched.
func (s *Store) BulkReplaceWithOptions(opts BulkOptions, fn func(b *BulkLoader) error) (err error) {
	if s == nil {
		return ErrClosed
	}

	s.compactMu.Lock()
	defer s.compactMu.Unlock()

	s.txMu.Lock()
	defer s.txMu.Unlock()

	if s.closing.Load() {
		return ErrClosed
	}

	var view = s.live.Load()
	if view == nil {
		return ErrClosed
	}

	if err = view.generation.index.WriteError(); err != nil {
		return err
	}

	if fn == nil {
		return nil
	}

	var (
		oldDir          = view.generation.dir
		sortBufferBytes = resolveBulkSortBufferBytes(opts)
		dst             *generation
		loader          *BulkLoader
		manifest        string
		published       bool
		keepOldDir      bool
	)

	defer func() {
		if loader != nil {
			err = errors.Join(err, loader.close())
		}

		if manifest != "" && !published {
			err = errors.Join(err, removeManifest(manifest))
		}

		if dst != nil && !published {
			err = errors.Join(err, dst.discard())
		}
	}()

	if dst, err = createDetachedGeneration(filepath.Dir(oldDir), s.syncMode); err != nil {
		return err
	}

	loader = newBulkLoader(dst, sortBufferBytes, &s.closing)
	if err = fn(loader); err != nil {
		return err
	}

	loader.closed = true

	var builtRoot uint64
	if builtRoot, err = loader.finish(); err != nil {
		return err
	}

	if s.closing.Load() {
		return ErrClosed
	}

	if manifest, err = dst.preparePublish(); err != nil {
		return err
	}

	var manifestConsumed bool
	published, keepOldDir, manifestConsumed, err = s.finishBulkReplace(dst, builtRoot, manifest)
	if manifestConsumed {
		manifest = ""
	}

	if err != nil {
		return err
	}

	if !keepOldDir {
		err = errors.Join(err, removeGeneration(oldDir))
	}

	return err
}

func (s *Store) finishBulkReplace(dst *generation, builtRoot uint64, manifest string) (published, keepOldDir, manifestConsumed bool, err error) {
	err = s.writer.submit(writeRequest{
		barrier: func() error {
			if s.closing.Load() {
				return ErrClosed
			}

			var (
				view   *snapshot
				finErr error
			)

			if view, finErr = s.writable(); finErr != nil {
				return finErr
			}

			var (
				old     = view.generation
				renamed bool
			)

			switch {
			case s.publishManifestHook != nil:
				renamed, finErr = s.publishManifestHook(dst, manifest)
			default:
				renamed, finErr = dst.publishManifest(manifest)
			}

			manifestConsumed = renamed
			if !renamed {
				return finErr
			}

			published = true
			dst.pinnedCount = &s.pinnedGenerations
			s.pinnedGenerations.Add(1)
			s.live.Store(&snapshot{
				generation: dst,
				epoch:      dst.activeEpoch,
				epochTag:   dst.activeEpoch.tag,
				root:       builtRoot,
			})
			if finErr != nil {
				// Keep both generations because either manifest may survive a crash.
				finErr = fmt.Errorf("bulk replace publication requires reopen: %w", finErr)
				dst.index.BlockWrites(finErr)
				keepOldDir = true
				return errors.Join(finErr, old.retire())
			}

			s.maybeTriggerAutoCompact(dst)
			return old.retire()
		},
	})
	return published, keepOldDir, manifestConsumed, err
}

// Compact rewrites live records into a new index and value log without pausing
// concurrent writes during the rebuild, then applies any mutations committed in
// the meantime before publishing the new generation. Existing reader snapshots
// remain available. A failure syncing the published manifest requires reopening
// before writes.
func (s *Store) Compact() (err error) {
	s.compactMu.Lock()
	defer s.compactMu.Unlock()
	return s.compactLocked()
}

func (s *Store) compactLocked() (err error) {
	if s.closing.Load() {
		return ErrClosed
	}

	var (
		c          *Cursor
		holdEpoch  *readEpoch
		holdTag    uint64
		oldDir     string
		recording  bool
		published  bool
		keepOldDir bool
		dst        *generation
		manifest   string
	)

	if c, holdEpoch, holdTag, oldDir, err = s.startCompaction(); err != nil {
		return err
	}
	recording = true

	defer func() {
		if recording {
			_ = s.abortCompaction()
		}
		if c != nil {
			err = errors.Join(err, c.Close())
		}
		if holdEpoch != nil {
			err = errors.Join(err, holdEpoch.release(0, holdTag))
		}
		if manifest != "" && !published {
			err = errors.Join(err, removeManifest(manifest))
		}
		if dst != nil && !published {
			err = errors.Join(err, dst.discard())
		}
	}()

	if dst, err = createDetachedGeneration(filepath.Dir(oldDir), s.syncMode); err != nil {
		return err
	}

	var rebuiltRoot uint64
	if rebuiltRoot, err = dst.rebuild(c, &s.closing); err != nil {
		return err
	}
	if s.compactHook != nil {
		if err = s.compactHook(); err != nil {
			return err
		}
	}
	if s.closing.Load() {
		return ErrClosed
	}

	if manifest, err = dst.preparePublish(); err != nil {
		return err
	}

	var manifestConsumed bool
	published, keepOldDir, manifestConsumed, err = s.finishCompaction(dst, rebuiltRoot, manifest)
	recording = false
	if manifestConsumed {
		manifest = ""
	}
	if err != nil {
		return err
	}

	if c != nil {
		err = errors.Join(err, c.Close())
		c = nil
	}
	if holdEpoch != nil {
		err = errors.Join(err, holdEpoch.release(0, holdTag))
		holdEpoch = nil
	}
	if !keepOldDir {
		err = errors.Join(err, removeGeneration(oldDir))
	}

	return err
}

// Close drains accepted writes before stopping the store. Previously opened
// cursors stay valid and release their files when they finish.
func (s *Store) Close() (err error) {
	s.closing.Store(true)
	s.stopAutoCompactSignal()
	s.writer.mu.Lock()
	s.writer.stop()
	s.writer.mu.Unlock()
	s.waitAutoCompact()

	s.compactMu.Lock()
	defer s.compactMu.Unlock()

	view := s.live.Swap(nil)
	if view == nil {
		return nil
	}

	return errors.Join(view.generation.retire(), s.lock.close())
}

func (s *Store) pin(shard uint32) (view *snapshot, err error) {
	for {
		view = s.live.Load()
		if view == nil {
			return nil, ErrClosed
		}
		if view.epoch.retain(shard, view.epochTag) {
			return view, nil
		}
	}
}

func (s *Store) getScratch() (buf *[]byte) {
	if v := s.scratchPool.Get(); v != nil {
		return v.(*[]byte)
	}

	return new([]byte)
}

func (s *Store) putScratch(buf *[]byte) {
	if buf == nil || cap(*buf) > maxPooledScratch {
		return
	}

	*buf = (*buf)[:0]
	s.scratchPool.Put(buf)
}

func (s *Store) write(mutations []tree.Mutation) (err error) {
	var framed = make([]tree.Mutation, len(mutations))
	for i, m := range mutations {
		m.Key = frameBucketKey(rootBucketPrefix, m.Key)
		framed[i] = m
	}

	return s.writeRaw(framed)
}

func (s *Store) writeRaw(mutations []tree.Mutation) (err error) {
	s.txMu.RLock()
	defer s.txMu.RUnlock()

	return s.writeRawUnlocked(mutations)
}

func (s *Store) writeRawUnlocked(mutations []tree.Mutation) (err error) {
	return s.writer.submit(writeRequest{mutations: mutations})
}

// writable is used only by the single writer.
func (s *Store) writable() (view *snapshot, err error) {
	view = s.live.Load()
	if view == nil {
		return nil, ErrClosed
	}
	if err = view.generation.index.WriteError(); err != nil {
		return nil, err
	}

	return view, nil
}

// commit applies accepted requests in order and publishes their final root together.
func (s *Store) commit(batch []writeRequest) (err error) {
	var view *snapshot
	if view, err = s.writable(); err != nil {
		return err
	}
	if err = view.generation.drainEpochs(); err != nil {
		return err
	}

	s.writer.edit.Reset(view.generation.read, view.root)
	defer s.writer.edit.Reset(nil, 0)
	if err = s.writer.applyBatch(batch); err != nil {
		return err
	}

	s.writer.batch.Reset(view.generation.values)
	defer s.writer.batch.Reset(nil)

	var root uint64
	if root, err = view.generation.commit(&s.writer.edit, &s.writer.batch); err != nil {
		return err
	}

	if dead := s.writer.edit.DeadValueBytes(); dead > 0 {
		view.generation.deadValueBytes.Add(dead)
	}

	if s.writer.deltas.active {
		s.writer.deltas.recordBatch(batch)
	}

	if root != view.root {
		var retired = s.writer.edit.Retired()
		switch len(retired) > 0 {
		case true:
			var prev, next = view.generation.rotateEpoch(retired)
			s.live.Store(&snapshot{
				generation: view.generation,
				epoch:      next,
				epochTag:   next.tag,
				root:       root,
			})
			err = prev.retire()
			s.maybeTriggerAutoCompact(view.generation)
			return err
		default:
			s.live.Store(&snapshot{
				generation: view.generation,
				epoch:      view.epoch,
				epochTag:   view.epochTag,
				root:       root,
			})
		}
	}

	s.maybeTriggerAutoCompact(view.generation)
	return nil
}

func (s *Store) startAutoCompact() {
	if s.disableAutoCompact {
		return
	}

	s.autoCompactCh = make(chan struct{}, 1)
	s.autoCompactStop = make(chan struct{})
	s.autoCompactDone = make(chan struct{})
	go s.runAutoCompact()
}

func (s *Store) stopAutoCompactSignal() {
	if s.autoCompactStop == nil {
		return
	}

	s.autoCompactOnce.Do(func() {
		close(s.autoCompactStop)
	})
}

func (s *Store) waitAutoCompact() {
	if s.autoCompactDone == nil {
		return
	}

	<-s.autoCompactDone
}

func (s *Store) shouldAutoCompact(g *generation) (ok bool) {
	if s.disableAutoCompact || g == nil {
		return false
	}

	var (
		indexBytes    = int64(g.index.PageCount()) * disk.PageSize
		valueLogBytes = int64(g.values.Size())
		totalBytes    = indexBytes + valueLogBytes
	)

	if totalBytes < s.autoCompactMinBytes {
		return false
	}

	var (
		deadIndexBytes = int64(g.priorDeadPages+g.index.FreePageCount()) * disk.PageSize
		deadValueBytes = int64(g.deadValueBytes.Load())
		deadBytes      = deadIndexBytes + deadValueBytes
	)

	return float64(deadBytes) >= float64(totalBytes)*s.autoCompactDeadRatio
}

func (s *Store) maybeTriggerAutoCompact(g *generation) {
	if s.disableAutoCompact || s.closing.Load() || s.autoCompactCh == nil {
		return
	}

	if !s.shouldAutoCompact(g) {
		return
	}

	select {
	case s.autoCompactCh <- struct{}{}:
	default:
	}
}

func (s *Store) runAutoCompact() {
	defer close(s.autoCompactDone)

	for {
		select {
		case <-s.autoCompactStop:
			return

		case <-s.autoCompactCh:
			if s.closing.Load() || s.autoCompact() {
				return
			}
		}
	}
}

// Keep admission and the rebuild on one generation, even when a manual
// compaction is competing for the same store.
func (s *Store) autoCompact() (stop bool) {
	s.compactMu.Lock()
	defer s.compactMu.Unlock()
	if s.closing.Load() {
		return true
	}

	var view = s.live.Load()
	if view == nil || !s.shouldAutoCompact(view.generation) {
		return false
	}

	var err error
	if s.autoCompactHooks.Before != nil {
		if err = s.autoCompactHooks.Before(); err != nil {
			err = fmt.Errorf("%w: %w", ErrAutoCompactDeferred, err)
		} else if !s.shouldAutoCompact(view.generation) {
			err = ErrAutoCompactDeferred
		}
	}
	if err == nil {
		err = s.compactLocked()
		stop = errors.Is(err, ErrClosed) || errors.Is(err, ErrCompactionUncertain)
	}
	if s.autoCompactHooks.After != nil {
		s.autoCompactHooks.After(err)
	}

	return stop || s.closing.Load()
}

func (s *Store) startCompaction() (c *Cursor, holdEpoch *readEpoch, holdTag uint64, oldDir string, err error) {
	err = s.writer.submit(writeRequest{
		barrier: func() error {
			if s.closing.Load() {
				return ErrClosed
			}

			var (
				view     *snapshot
				startErr error
			)

			if view, startErr = s.writable(); startErr != nil {
				return startErr
			}
			if !view.epoch.retain(0, view.epochTag) {
				return ErrClosed
			}
			if !view.epoch.retain(0, view.epochTag) {
				return errors.Join(ErrClosed, view.epoch.release(0, view.epochTag))
			}

			// Compaction always verifies value-log checksums before copying records.
			if c, startErr = newCursor(view, 0, nil, nil, nil, true); startErr != nil {
				return errors.Join(startErr, view.epoch.release(0, view.epochTag))
			}

			holdEpoch = view.epoch
			holdTag = view.epochTag
			oldDir = view.generation.dir
			s.writer.deltas.start()
			return nil
		},
	})
	return c, holdEpoch, holdTag, oldDir, err
}

func (s *Store) abortCompaction() (err error) {
	return s.writer.submit(writeRequest{
		barrier: func() error {
			s.writer.deltas.stop()
			return nil
		},
	})
}

func (s *Store) finishCompaction(dst *generation, rebuiltRoot uint64, manifest string) (published, keepOldDir, manifestConsumed bool, err error) {
	err = s.writer.submit(writeRequest{
		barrier: func() error {
			defer s.writer.deltas.stop()

			if s.closing.Load() {
				return ErrClosed
			}

			var (
				view   *snapshot
				finErr error
			)

			if view, finErr = s.writable(); finErr != nil {
				return finErr
			}

			var (
				old  = view.generation
				root = rebuiltRoot
			)

			if s.writer.deltas.len() > 0 {
				if root, finErr = s.applyCompactionDeltas(old, dst, root); finErr != nil {
					return finErr
				}
			}

			var renamed bool
			switch {
			case s.publishManifestHook != nil:
				renamed, finErr = s.publishManifestHook(dst, manifest)
			default:
				renamed, finErr = dst.publishManifest(manifest)
			}
			manifestConsumed = renamed
			if !renamed {
				return finErr
			}

			published = true
			dst.pinnedCount = &s.pinnedGenerations
			s.pinnedGenerations.Add(1)
			s.live.Store(&snapshot{
				generation: dst,
				epoch:      dst.activeEpoch,
				epochTag:   dst.activeEpoch.tag,
				root:       root,
			})
			if finErr != nil {
				// Keep both generations because either manifest may survive a crash.
				finErr = fmt.Errorf("%w: %w", ErrCompactionUncertain, finErr)
				dst.index.BlockWrites(finErr)
				keepOldDir = true
				return errors.Join(finErr, old.retire())
			}

			s.compactions.Add(1)
			return old.retire()
		},
	})
	return published, keepOldDir, manifestConsumed, err
}

func (s *Store) applyCompactionDeltas(old, dst *generation, root uint64) (out uint64, err error) {
	var muts = s.writer.deltas.coalesced()
	if len(muts) == 0 {
		return root, nil
	}
	if err = copyCompactionStreamRefs(old.values, dst.values, muts); err != nil {
		return 0, err
	}

	s.writer.edit.Reset(dst.read, root)
	defer s.writer.edit.Reset(nil, 0)
	if err = s.writer.edit.ApplySorted(muts); err != nil {
		return 0, err
	}

	s.writer.batch.Reset(dst.values)
	defer s.writer.batch.Reset(nil)
	if out, err = dst.commit(&s.writer.edit, &s.writer.batch); err != nil {
		return 0, err
	}

	if dead := s.writer.edit.DeadValueBytes(); dead > 0 {
		dst.deadValueBytes.Add(dead)
	}

	if retired := s.writer.edit.Retired(); len(retired) > 0 {
		dst.pages.Invalidate(retired)
		if err = dst.index.Reclaim(retired); err != nil {
			return 0, err
		}
	}

	return out, nil
}
