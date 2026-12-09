package kura

import (
	"errors"
	"path/filepath"

	"github.com/mojura/kura/internal/tree"
)

type benchmarkOpener func(dir string) (benchmarkStore, error)

type benchmarkStore interface {
	write([]tree.Mutation) error
	Get([]byte) ([]byte, error)
	scan(start, end []byte, visit func(key, value []byte) error) error
	sizes() (indexBytes, logBytes int64, err error)
	Close() error
}

func newKuraBenchmarkStore(dir string) (s *kuraBenchmarkStore, err error) {
	s = &kuraBenchmarkStore{}
	if s.Store, err = NewStore(dir); err != nil {
		return nil, err
	}

	return s, nil
}

type kuraBenchmarkStore struct {
	*Store
}

func (s *kuraBenchmarkStore) scan(start, end []byte, visit func(key, value []byte) error) (err error) {
	var it *Cursor
	if it, err = s.Scan(start, end); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, it.Close()) }()

	for k, _ := it.Next(); k != nil; k, _ = it.Next() {
		if err = visit(it.Key(), it.Value()); err != nil {
			return err
		}
	}

	return it.Err()
}

func (s *kuraBenchmarkStore) sizes() (indexBytes, logBytes int64, err error) {
	var dir = s.live.Load().generation.dir
	if indexBytes, err = benchmarkFileSize(filepath.Join(dir, indexFile)); err != nil {
		return 0, 0, err
	}
	if logBytes, err = benchmarkFileSize(filepath.Join(dir, valueFile)); err != nil {
		return 0, 0, err
	}

	return indexBytes, logBytes, nil
}

func openKuraBenchmark(dir string) (s benchmarkStore, err error) {
	var store *kuraBenchmarkStore
	if store, err = newKuraBenchmarkStore(dir); err != nil {
		return nil, err
	}

	return store, nil
}

func openKuraBenchmarkWithOptions(options Options) (open benchmarkOpener) {
	return func(dir string) (s benchmarkStore, err error) {
		var store = &kuraBenchmarkStore{}
		if store.Store, err = NewStoreWithOptions(dir, options); err != nil {
			return nil, err
		}

		return store, nil
	}
}
