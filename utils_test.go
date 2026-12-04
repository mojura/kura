package kura

import (
	"bytes"
	"fmt"
	"os"
	"slices"
	"testing"
)

func openTestStore(t *testing.T, dir string) (s *Store) {
	t.Helper()
	return openTestStoreWithOptions(t, dir, Options{})
}

func openTestStoreWithOptions(t *testing.T, dir string, options Options) (s *Store) {
	t.Helper()
	var err error
	if s, err = NewStoreWithOptions(dir, options); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	return s
}

func assertStoreValue(t *testing.T, s *Store, key, want []byte) {
	t.Helper()
	got, err := s.Get(key)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("Get(%q) returned %q, %v, want %q", key, got, err, want)
	}
	if len(got) == 0 {
		return
	}
	got[0] ^= 1
	got, err = s.Get(key)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("Get(%q) changed after mutating the previous result", key)
	}
}

func assertStoreContents(t *testing.T, s *Store, want map[string][]byte) {
	t.Helper()
	var keys = make([]string, 0, len(want))
	for key := range want {
		keys = append(keys, key)
	}

	slices.Sort(keys)
	it, err := s.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := it.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()
	for i, key := range keys {
		if !it.Next() || string(it.Key()) != key || !bytes.Equal(it.Value(), want[key]) {
			t.Fatalf("scan entry %d does not match the sorted model (error %v)", i, it.Err())
		}
		assertStoreValue(t, s, []byte(key), want[key])
	}

	if it.Next() || it.Err() != nil {
		t.Fatalf("expected scan exhaustion, got extra entry or error %v", it.Err())
	}
}

func countCompactPages(t *testing.T, g *generation, offset uint64) (count uint64) {
	t.Helper()
	n, err := g.read.ReadNode(offset)
	if err != nil {
		t.Fatal(err)
	}
	count = 1
	if n.IsBranch() {
		for i := 0; i < n.Count(); i++ {
			var child uint64
			if child, err = n.Child(i, offset); err != nil {
				t.Fatal(err)
			}
			count += countCompactPages(t, g, child)
		}
	}

	return count
}

func benchmarkFileSize(path string) (size int64, err error) {
	var info os.FileInfo
	if info, err = os.Stat(path); err != nil {
		return 0, fmt.Errorf("stat benchmark file %q: %w", path, err)
	}

	return info.Size(), nil
}
