//go:build lmdb

package kura

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/PowerDNS/lmdb-go/lmdb"

	"github.com/mojura/kura/internal/tree"
)

const (
	lmdbBenchmarkDB = "keys"
	lmdbMapSize     = 4 << 30
	lmdbMaxReaders  = 256
)

// BenchmarkLMDBMillion runs the Kura million-key workload against LMDB.
func BenchmarkLMDBMillion(b *testing.B) {
	benchmarkMillion(b, openLMDBBenchmark)
}

// TestLMDBBenchmarkStore verifies durable writes and both copied and raw LMDB read paths.
func TestLMDBBenchmarkStore(t *testing.T) {
	s, err := newLMDBBenchmarkStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	var mutations = []tree.Mutation{
		{Key: []byte("k1"), Value: []byte("v1")},
		{Key: []byte("k2"), Value: []byte("v2")},
		{Key: []byte("k3"), Value: []byte("v3")},
	}
	if err = s.write(mutations); err != nil {
		t.Fatal(err)
	}

	got, err := s.Get([]byte("k2"))
	if err != nil || !bytes.Equal(got, []byte("v2")) {
		t.Fatalf("Get(k2) = %q, %v; want v2", got, err)
	}

	if _, err = s.Get([]byte("missing")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(missing) error = %v; want ErrNotFound", err)
	}

	txn, err := s.openRawReadTxn()
	if err != nil {
		t.Fatal(err)
	}
	defer txn.Abort()

	if err = txn.Renew(); err != nil {
		t.Fatal(err)
	}

	raw, err := txn.Get(s.dbi, []byte("k2"))
	if err != nil || !bytes.Equal(raw, []byte("v2")) {
		t.Fatalf("raw Get(k2) = %q, %v; want v2", raw, err)
	}

	cur, err := txn.OpenCursor(s.dbi)
	if err != nil {
		t.Fatal(err)
	}
	defer cur.Close()

	var seen int
	if err = scanLMDBRange(cur, []byte("k1"), []byte("k3"), func(key, value []byte) error {
		seen++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if seen != 2 {
		t.Fatalf("raw scan saw %d entries, want 2", seen)
	}

	txn.Reset()

	var scanned []string
	if err = s.scan([]byte("k1"), []byte("k3"), func(key, value []byte) error {
		scanned = append(scanned, string(key)+"="+string(value))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(scanned) != 2 || scanned[0] != "k1=v1" || scanned[1] != "k2=v2" {
		t.Fatalf("copied scan = %v; want [k1=v1 k2=v2]", scanned)
	}

	indexBytes, logBytes, err := s.sizes()
	if err != nil || indexBytes <= 0 || logBytes != 0 {
		t.Fatalf("sizes() = (%d, %d, %v); want (>0, 0, nil)", indexBytes, logBytes, err)
	}
}

func newLMDBBenchmarkStore(dir string) (s *lmdbBenchmarkStore, err error) {
	if dir, err = prepareStoreDirectory(dir); err != nil {
		return nil, err
	}

	var env *lmdb.Env
	if env, err = lmdb.NewEnv(); err != nil {
		return nil, fmt.Errorf("create lmdb environment: %w", err)
	}

	s = &lmdbBenchmarkStore{
		env: env,
		dir: dir,
	}

	if err = s.configure(); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	if err = s.env.Open(dir, 0, 0o600); err != nil {
		return nil, errors.Join(fmt.Errorf("open lmdb environment %q: %w", dir, err), s.Close())
	}
	if err = s.openDBI(); err != nil {
		return nil, errors.Join(err, s.Close())
	}

	return s, nil
}

type lmdbBenchmarkStore struct {
	env *lmdb.Env
	dir string
	dbi lmdb.DBI
}

func (s *lmdbBenchmarkStore) configure() (err error) {
	if err = s.env.SetMapSize(lmdbMapSize); err != nil {
		return fmt.Errorf("set lmdb map size: %w", err)
	}
	if err = s.env.SetMaxReaders(lmdbMaxReaders); err != nil {
		return fmt.Errorf("set lmdb max readers: %w", err)
	}
	if err = s.env.SetMaxDBs(1); err != nil {
		return fmt.Errorf("set lmdb max dbs: %w", err)
	}

	return nil
}

func (s *lmdbBenchmarkStore) openDBI() (err error) {
	if err = s.env.Update(func(txn *lmdb.Txn) (openErr error) {
		s.dbi, openErr = txn.CreateDBI(lmdbBenchmarkDB)
		return openErr
	}); err != nil {
		return fmt.Errorf("create lmdb benchmark database: %w", err)
	}

	return nil
}

func (s *lmdbBenchmarkStore) write(mutations []tree.Mutation) (err error) {
	if err = s.env.Update(func(txn *lmdb.Txn) (putErr error) {
		for _, mutation := range mutations {
			if putErr = txn.Put(s.dbi, mutation.Key, mutation.Value, 0); putErr != nil {
				return putErr
			}
		}

		return nil
	}); err != nil {
		return fmt.Errorf("commit lmdb benchmark batch: %w", err)
	}

	return nil
}

// Get returns a caller-owned copy after closing the read transaction.
func (s *lmdbBenchmarkStore) Get(key []byte) (value []byte, err error) {
	if err = s.env.View(func(txn *lmdb.Txn) (getErr error) {
		value, getErr = txn.Get(s.dbi, key)
		return getErr
	}); err != nil {
		if lmdb.IsNotFound(err) {
			return nil, ErrNotFound
		}

		return nil, fmt.Errorf("read lmdb benchmark key: %w", err)
	}

	return value, nil
}

func (s *lmdbBenchmarkStore) scan(start, end []byte, visit func(key, value []byte) error) (err error) {
	if err = s.env.View(func(txn *lmdb.Txn) (scanErr error) {
		var cur *lmdb.Cursor
		if cur, scanErr = txn.OpenCursor(s.dbi); scanErr != nil {
			return scanErr
		}
		defer cur.Close()

		return scanLMDBRange(cur, start, end, visit)
	}); err != nil {
		return fmt.Errorf("scan lmdb benchmark range: %w", err)
	}

	return nil
}

func (s *lmdbBenchmarkStore) openRawReadTxn() (txn *lmdb.Txn, err error) {
	if txn, err = s.env.BeginTxn(nil, lmdb.Readonly); err != nil {
		return nil, fmt.Errorf("begin lmdb raw read transaction: %w", err)
	}

	txn.RawRead = true
	txn.Reset()
	return txn, nil
}

func (s *lmdbBenchmarkStore) openRawReadCursor() (txn *lmdb.Txn, cur *lmdb.Cursor, err error) {
	if txn, err = s.env.BeginTxn(nil, lmdb.Readonly); err != nil {
		return nil, nil, fmt.Errorf("begin lmdb raw scan transaction: %w", err)
	}

	txn.RawRead = true
	if cur, err = txn.OpenCursor(s.dbi); err != nil {
		txn.Abort()
		return nil, nil, fmt.Errorf("open lmdb raw scan cursor: %w", err)
	}

	txn.Reset()
	return txn, cur, nil
}

func (s *lmdbBenchmarkStore) sizes() (indexBytes, logBytes int64, err error) {
	if indexBytes, err = benchmarkFileSize(filepath.Join(s.dir, "data.mdb")); err != nil {
		return 0, 0, err
	}

	return indexBytes, 0, nil
}

// Close releases the benchmark LMDB environment.
func (s *lmdbBenchmarkStore) Close() (err error) {
	if s.env == nil {
		return nil
	}

	if err = s.env.Close(); err != nil {
		return fmt.Errorf("close lmdb benchmark environment: %w", err)
	}

	s.env = nil
	return nil
}

func openLMDBBenchmark(dir string) (s benchmarkStore, err error) {
	var store *lmdbBenchmarkStore
	if store, err = newLMDBBenchmarkStore(dir); err != nil {
		return nil, err
	}

	return store, nil
}

func scanLMDBRange(cur *lmdb.Cursor, start, end []byte, visit func(key, value []byte) error) (err error) {
	var op uint = lmdb.SetRange
	if len(start) == 0 {
		op = lmdb.First
	}

	key, value, err := cur.Get(start, nil, op)
	for err == nil && (len(end) == 0 || bytes.Compare(key, end) < 0) {
		if err = visit(key, value); err != nil {
			return err
		}

		key, value, err = cur.Get(nil, nil, lmdb.Next)
	}

	if lmdb.IsNotFound(err) {
		return nil
	}

	return err
}
