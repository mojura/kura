package kura

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sync/atomic"
)

var (
	// ErrNotFound indicates that a key is absent from the captured root.
	ErrNotFound = errors.New("key not found")
	// ErrClosed indicates that the store has been closed.
	ErrClosed = errors.New("store is closed")
	// ErrStoreLocked indicates that another store has opened this directory.
	ErrStoreLocked = errors.New("store is locked")
	// ErrKeyTooLarge indicates that a key exceeds the size supported by a page.
	ErrKeyTooLarge = errors.New("key exceeds 1971 bytes")
	// ErrValueTooLarge indicates that a value cannot be encoded in the log.
	ErrValueTooLarge = errors.New("value exceeds the supported log record size")
)

// NewStore opens or creates a store directory under an existing parent.
// One store at a time may open the same directory.
func NewStore(dir string) (s *Store, err error) {
	dir, err = filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve store directory: %w", err)
	}
	if err = mkdirStore(dir); err != nil {
		return nil, err
	}

	lock, err := newStoreLock(dir)
	if err != nil {
		return nil, err
	}

	g, err := loadGeneration(dir)
	if err != nil {
		return nil, errors.Join(err, lock.close())
	}

	s = &Store{lock: lock}
	s.live.Store(&snapshot{generation: g, root: g.index.meta.rootPageOffset})
	s.writer.start(s)
	return s, nil
}

// Store is a persistent byte-keyed map. Its methods are safe for concurrent use.
type Store struct {
	live   atomic.Pointer[snapshot]
	writer writer
	lock   *storeLock
}

// Get returns a caller-owned copy of a value from one committed snapshot.
// It returns ErrNotFound when the key is absent.
func (s *Store) Get(key []byte) (value []byte, err error) {
	view, err := s.pin()
	if err != nil {
		return nil, err
	}
	defer func() {
		if releaseErr := view.generation.release(); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
	}()

	return view.get(key)
}

// Put durably sets a value, replacing the existing entry for key if present.
// Empty keys and values are supported. Keys may contain up to 1,971 bytes.
func (s *Store) Put(key, value []byte) (err error) {
	if len(key) > maxKeySize {
		return ErrKeyTooLarge
	}
	if uint64(len(value)) > math.MaxUint32 || uint64(len(value))+uint64(len(key))+valueHeaderSize > math.MaxInt {
		return ErrValueTooLarge
	}

	return s.write([]mutation{{key: key, value: value}})
}

// Delete durably removes key. Deleting an absent key succeeds.
func (s *Store) Delete(key []byte) (err error) {
	if len(key) > maxKeySize {
		return ErrKeyTooLarge
	}

	return s.write([]mutation{{key: key, remove: true}})
}

// Scan captures the current snapshot and returns an ordered iterator over
// [start, end). A nil bound is unbounded. Close the iterator if stopping early.
func (s *Store) Scan(start, end []byte) (it *Iterator, err error) {
	view, err := s.pin()
	if err != nil {
		return nil, err
	}

	return newIterator(view, start, end)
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

	return errors.Join(view.generation.release(), s.lock.close())
}

func (s *Store) pin() (view *snapshot, err error) {
	for {
		view = s.live.Load()
		if view == nil {
			return nil, ErrClosed
		}
		if view.generation.retain() {
			return view, nil
		}
	}
}

func (s *Store) write(mutations []mutation) (err error) {
	return s.writer.submit(writeRequest{mutations: mutations})
}

// writable is used only by the single writer.
func (s *Store) writable() (view *snapshot, err error) {
	view = s.live.Load()
	if view == nil {
		return nil, ErrClosed
	}
	if err = view.generation.index.writeErr; err != nil {
		return nil, err
	}

	return view, nil
}

// commit applies one writer's mutations and publishes their final root together.
func (s *Store) commit(mutations []mutation) (err error) {
	view, err := s.writable()
	if err != nil {
		return err
	}

	tx := makeTransaction(view)
	for _, m := range mutations {
		if err = tx.apply(m); err != nil {
			return err
		}
	}

	root, err := tx.commit()
	if err != nil {
		return err
	}

	if root != view.root {
		s.live.Store(&snapshot{generation: view.generation, root: root})
	}
	return nil
}

func (s *Store) compact() (err error) {
	view, err := s.writable()
	if err != nil {
		return err
	}

	old := view.generation
	dst, err := createDetachedGeneration(filepath.Dir(old.dir))
	if err != nil {
		return err
	}

	var published bool
	defer func() {
		if !published {
			err = errors.Join(err, dst.release(), removeGeneration(dst.dir))
		}
	}()

	it, err := s.Scan(nil, nil)
	if err != nil {
		return err
	}

	var builder = compactBuilder{dst: dst}
	root, err := builder.build(it)
	if err = errors.Join(err, it.Close()); err != nil {
		return err
	}

	published, err = dst.publish()
	if !published {
		return err
	}

	s.live.Store(&snapshot{generation: dst, root: root})
	if err != nil {
		// Keep both generations because either manifest may survive a crash.
		dst.index.writeErr = fmt.Errorf("compaction publication requires reopen: %w", err)
		return errors.Join(dst.index.writeErr, old.release())
	}

	// Readers with old snapshots keep the unlinked files open.
	return errors.Join(old.release(), removeGeneration(old.dir))
}
