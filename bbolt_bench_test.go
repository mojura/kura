//go:build bbolt

package kura

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"go.etcd.io/bbolt"

	"github.com/mojura/kura/internal/tree"
)

const benchmarkBucket = "keys"

// BenchmarkBoltMillion runs the Kura million-key workload against bbolt.
func BenchmarkBoltMillion(b *testing.B) {
	benchmarkMillion(b, openBoltBenchmark)
}

func newBoltBenchmarkStore(dir string) (s *boltBenchmarkStore, err error) {
	if dir, err = prepareStoreDirectory(dir); err != nil {
		return nil, err
	}

	s = &boltBenchmarkStore{path: filepath.Join(dir, "bolt.db")}
	if s.db, err = bbolt.Open(s.path, 0o600, nil); err != nil {
		return nil, fmt.Errorf("open bbolt database: %w", err)
	}
	if err = s.createBucket(); err != nil {
		return nil, errors.Join(err, s.Close())
	}

	return s, nil
}

type boltBenchmarkStore struct {
	db   *bbolt.DB
	path string
}

func (s *boltBenchmarkStore) createBucket() (err error) {
	if err = s.db.Update(func(tx *bbolt.Tx) (createErr error) {
		_, createErr = tx.CreateBucket([]byte(benchmarkBucket))
		return createErr
	}); err != nil {
		return fmt.Errorf("create bbolt benchmark bucket: %w", err)
	}

	return nil
}

func (s *boltBenchmarkStore) write(mutations []tree.Mutation) (err error) {
	if err = s.db.Update(func(tx *bbolt.Tx) (putErr error) {
		var bucket = tx.Bucket([]byte(benchmarkBucket))
		for _, mutation := range mutations {
			if putErr = bucket.Put(mutation.Key, mutation.Value); putErr != nil {
				return putErr
			}
		}

		return nil
	}); err != nil {
		return fmt.Errorf("commit bbolt benchmark batch: %w", err)
	}

	return nil
}

// Get returns a caller-owned copy after closing the read transaction.
func (s *boltBenchmarkStore) Get(key []byte) (value []byte, err error) {
	if err = s.db.View(func(tx *bbolt.Tx) error {
		value = bytes.Clone(tx.Bucket([]byte(benchmarkBucket)).Get(key))
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read bbolt benchmark key: %w", err)
	}
	if value == nil {
		return nil, ErrNotFound
	}

	return value, nil
}

func (s *boltBenchmarkStore) scan(start, end []byte, visit func(key, value []byte) error) (err error) {
	if err = s.db.View(func(tx *bbolt.Tx) (scanErr error) {
		var cursor = tx.Bucket([]byte(benchmarkBucket)).Cursor()
		for key, value := cursor.Seek(start); key != nil && bytes.Compare(key, end) < 0; key, value = cursor.Next() {
			if scanErr = visit(bytes.Clone(key), bytes.Clone(value)); scanErr != nil {
				return scanErr
			}
		}

		return nil
	}); err != nil {
		return fmt.Errorf("scan bbolt benchmark range: %w", err)
	}

	return nil
}

func (s *boltBenchmarkStore) sizes() (indexBytes, logBytes int64, err error) {
	if indexBytes, err = benchmarkFileSize(s.path); err != nil {
		return 0, 0, err
	}

	return indexBytes, 0, nil
}

// Close releases the benchmark database.
func (s *boltBenchmarkStore) Close() (err error) {
	if err = s.db.Close(); err != nil {
		return fmt.Errorf("close bbolt benchmark database: %w", err)
	}

	return nil
}

func openBoltBenchmark(dir string) (s benchmarkStore, err error) {
	var store *boltBenchmarkStore
	if store, err = newBoltBenchmarkStore(dir); err != nil {
		return nil, err
	}

	return store, nil
}
