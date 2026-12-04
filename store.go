package kura

import (
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

const maxPooledScratch = 1 << 20

var (
	// ErrNotFound indicates that a key is absent from the captured root.
	ErrNotFound = errors.New("key not found")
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
)

// NewStore opens or creates a store directory under an existing parent using
// default options. One store at a time may open the same directory.
func NewStore(dir string) (s *Store, err error) {
	return NewStoreWithOptions(dir, Options{})
}

// NewStoreWithOptions opens or creates a store directory under an existing
// parent with the provided options. One store at a time may open the same directory.
func NewStoreWithOptions(dir string, options Options) (s *Store, err error) {
	if !options.SyncMode.Valid() {
		return nil, ErrInvalidSyncMode
	}

	if dir, err = prepareStoreDirectory(dir); err != nil {
		return nil, err
	}

	s = &Store{
		verifyValueChecksum: options.VerifyValueChecksum,
		syncMode:            options.SyncMode,
	}
	if s.lock, err = newStoreLock(dir); err != nil {
		return nil, err
	}

	var g *generation
	if g, err = loadGeneration(dir, options.SyncMode); err != nil {
		return nil, errors.Join(err, s.lock.close())
	}

	s.live.Store(&snapshot{
		generation: g,
		epoch:      g.activeEpoch,
		epochTag:   g.activeEpoch.tag,
		root:       g.index.Metadata().Root,
	})
	s.writer.start(s)
	return s, nil
}

// Store is a persistent byte-keyed map. Its methods are safe for concurrent use.
type Store struct {
	live                atomic.Pointer[snapshot]
	writer              writer
	lock                *storeLock
	verifyValueChecksum bool
	syncMode            SyncMode
	scratchPool         sync.Pool
}

// Get returns a caller-owned copy of a value from one committed snapshot.
// It returns ErrNotFound when the key is absent.
func (s *Store) Get(key []byte) (value []byte, err error) {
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

// View invokes fn with a read-only view of the value for key from one committed
// snapshot. The slice passed to fn is valid only for the duration of fn and
// must not be modified or retained after fn returns. It returns ErrNotFound
// when the key is absent.
func (s *Store) View(key []byte, fn func(val []byte) error) (err error) {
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

	var entry tree.Entry
	if entry, err = view.lookup(key); err != nil {
		return err
	}
	if entry.Ref.Length == 0 {
		return fn(entry.Value[:len(entry.Value):len(entry.Value)])
	}

	var (
		val []byte
		ok  bool
	)

	if val, ok, err = view.generation.values.ReadDirectView(entry.Key, entry.Ref, s.verifyValueChecksum); err != nil {
		return err
	}
	if ok {
		return fn(val)
	}

	var scratch = s.getScratch()
	defer s.putScratch(scratch)
	if val, err = view.generation.values.ReadView(entry.Key, entry.Ref, scratch, s.verifyValueChecksum); err != nil {
		return err
	}

	return fn(val)
}

// Read invokes fn with a scoped io.ReadSeeker over the value for key from one
// committed snapshot. The reader is invalidated before Read returns; calling
// Read or Seek on an escaped reader fails with ErrReaderClosed. It returns
// ErrNotFound when the key is absent.
func (s *Store) Read(key []byte, fn func(r io.ReadSeeker) error) (err error) {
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

	var entry tree.Entry
	if entry, err = view.lookup(key); err != nil {
		return err
	}

	var reader *scopedReader
	switch entry.Ref.Length {
	case 0:
		reader = newBytesScopedReader(entry.Value[:len(entry.Value):len(entry.Value)])
	default:
		var (
			mapped  []byte
			section *io.SectionReader
		)

		if mapped, section, err = view.generation.values.OpenValueSection(entry.Key, entry.Ref, s.verifyValueChecksum); err != nil {
			return err
		}

		switch section {
		case nil:
			reader = newBytesScopedReader(mapped)
		default:
			reader = newSectionScopedReader(section)
		}
	}

	defer reader.invalidate()
	return fn(reader)
}

// Put durably sets a value, replacing the existing entry for key if present.
// Empty keys and values are supported. Keys may contain up to 1,971 bytes.
func (s *Store) Put(key, value []byte) (err error) {
	if len(key) > tree.MaxKeySize {
		return ErrKeyTooLarge
	}
	if uint64(len(value)) > math.MaxUint32 || uint64(len(value))+uint64(len(key))+valuelog.HeaderSize > math.MaxInt {
		return ErrValueTooLarge
	}

	return s.write([]tree.Mutation{{Key: key, Value: value}})
}

// Delete durably removes key. Deleting an absent key succeeds.
func (s *Store) Delete(key []byte) (err error) {
	if len(key) > tree.MaxKeySize {
		return ErrKeyTooLarge
	}

	return s.write([]tree.Mutation{{Key: key, Remove: true}})
}

// Scan captures the current snapshot and returns an ordered iterator over
// [start, end). A nil bound is unbounded. Close the iterator if stopping early.
func (s *Store) Scan(start, end []byte) (it *Iterator, err error) {
	return s.scan(start, end, s.verifyValueChecksum)
}

func (s *Store) scan(start, end []byte, verifyChecksum bool) (it *Iterator, err error) {
	var shard = keyShard(start)
	if len(start) == 0 {
		shard = keyShard(end)
	}

	var view *snapshot
	if view, err = s.pin(shard); err != nil {
		return nil, err
	}

	return newIterator(view, shard, start, end, verifyChecksum)
}

// Compact rewrites live records into a new index and value log. It pauses
// writes while rebuilding and leaves existing reader snapshots available.
// A failure syncing the published manifest requires reopening before writes.
func (s *Store) Compact() (err error) {
	return s.writer.submit(writeRequest{compact: true})
}

// Close drains accepted writes before stopping the store. Previously opened
// iterators stay valid and release their files when they finish.
func (s *Store) Close() (err error) {
	s.writer.mu.Lock()
	defer s.writer.mu.Unlock()
	s.writer.stop()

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
			return prev.retire()
		default:
			s.live.Store(&snapshot{
				generation: view.generation,
				epoch:      view.epoch,
				epochTag:   view.epochTag,
				root:       root,
			})
		}
	}

	return nil
}

func (s *Store) compact() (err error) {
	var view *snapshot
	if view, err = s.writable(); err != nil {
		return err
	}

	var (
		old = view.generation
		dst *generation
	)

	if dst, err = createDetachedGeneration(filepath.Dir(old.dir), s.syncMode); err != nil {
		return err
	}

	var published bool
	defer func() {
		if !published {
			err = errors.Join(err, dst.discard())
		}
	}()

	var root uint64
	if root, err = s.rebuild(dst); err != nil {
		return err
	}

	published, err = dst.publish()
	if !published {
		return err
	}

	s.live.Store(&snapshot{
		generation: dst,
		epoch:      dst.activeEpoch,
		epochTag:   dst.activeEpoch.tag,
		root:       root,
	})
	if err != nil {
		// Keep both generations because either manifest may survive a crash.
		err = fmt.Errorf("compaction publication requires reopen: %w", err)
		dst.index.BlockWrites(err)
		return errors.Join(err, old.retire())
	}

	// Readers with old snapshots keep the unlinked files open.
	return old.discard()
}

func (s *Store) rebuild(dst *generation) (root uint64, err error) {
	var it *Iterator
	// Compaction always verifies value-log checksums before copying records.
	if it, err = s.scan(nil, nil, true); err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	return dst.rebuild(it)
}
