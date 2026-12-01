package kura

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

func Test_Store_Compact(t *testing.T) {
	const count = 448
	dir := t.TempDir()
	s := openTestStore(t, dir)
	var (
		initial   []tree.Mutation
		updates   []tree.Mutation
		want      = make(map[string][]byte)
		logLength uint64
	)

	for i := 0; i < count; i++ {
		var key = []byte(fmt.Sprintf("%03d", i))
		if i%2 == 0 {
			key = append(key, bytes.Repeat([]byte{'k'}, tree.MaxKeySize-len(key))...)
		}
		var old = bytes.Repeat([]byte{byte(i)}, 512)
		initial = append(initial, tree.Mutation{Key: key, Value: old})
		if i%5 == 0 {
			updates = append(updates, tree.Mutation{Key: key, Remove: true})
			continue
		}

		var value = []byte{byte(i), byte(i + 1)}
		if i%2 == 0 {
			value = bytes.Repeat(value, 256)
			logLength += uint64(valuelog.HeaderSize + len(key) + len(value))
		}
		updates = append(updates, tree.Mutation{Key: key, Value: value})
		want[string(key)] = value
	}

	if err := s.write(initial); err != nil {
		t.Fatal(err)
	}
	it, err := s.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := it.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	if err = s.write(updates); err != nil {
		t.Fatal(err)
	}
	var old = s.live.Load().generation
	var oldPages = old.index.Metadata().PageCount
	var oldLogSize = old.values.Size()
	var compacted = make(chan error, 1)
	go func() { compacted <- s.Compact() }()
	for i, entry := range initial {
		if i == count/2 {
			if err = <-compacted; err != nil {
				t.Fatal(err)
			}
			if _, err = os.Stat(old.dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("obsolete generation remains: %v", err)
			}
			if old.refs.Load() != 1 {
				t.Fatal("old snapshot did not keep the unlinked generation pinned")
			}
		}
		if !it.Next() || !bytes.Equal(it.Key(), entry.Key) || !bytes.Equal(it.Value(), entry.Value) {
			t.Fatalf("old snapshot entry %d: %v", i, it.Err())
		}
	}

	if it.Next() || it.Err() != nil || old.refs.Load() != 0 {
		t.Fatalf("old snapshot did not finish: %v", it.Err())
	}

	var view = s.live.Load()
	var g = view.generation
	var pages = g.index.Metadata().PageCount
	if pages >= oldPages || pages <= uint64(64) || countCompactPages(t, g, view.root)+2 != pages {
		t.Fatalf("compacted index has %d pages, old index had %d", pages, oldPages)
	}
	if size := g.values.Size(); size >= oldLogSize || size != logLength {
		t.Fatalf("compacted log has %d bytes, want %d out of %d", size, logLength, oldLogSize)
	}
	assertStoreContents(t, s, want)

	var updated = initial[2].Key
	if err = s.Put(updated, []byte("new value")); err != nil {
		t.Fatal(err)
	}
	want[string(updated)] = []byte("new value")
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, dir)
	assertStoreContents(t, s, want)
}

func Test_Store_CompactEmpty(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	if err := s.Put(nil, bytes.Repeat([]byte{1}, 512)); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Compact(); err != nil {
		t.Fatal(err)
	}
	var view = s.live.Load()
	if view.root != 0 || view.generation.index.Metadata().PageCount != 2 || view.generation.values.Size() != 0 {
		t.Fatal("compacted empty store retained data")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, dir)
	assertStoreContents(t, s, nil)
}

func Test_Store_CompactRecoversEarlierSuperblock(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	var key = []byte("external")
	var value = bytes.Repeat([]byte{1}, 512)
	if err := s.Put(key, value); err != nil {
		t.Fatal(err)
	}
	if err := s.Compact(); err != nil {
		t.Fatal(err)
	}
	var g = s.live.Load().generation
	var offset = int64(g.index.Metadata().TxID%2) * disk.PageSize
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(g.dir, indexFile), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := f.WriteAt([]byte{0}, offset)
	if err = errors.Join(writeErr, f.Close()); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, dir)
	assertStoreValue(t, s, key, value)
}

func Test_Store_CompactFailureKeepsCurrent(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	var key = []byte("external")
	var value = bytes.Repeat([]byte{1}, 512)
	if err := s.Put(key, value); err != nil {
		t.Fatal(err)
	}
	var view = s.live.Load()
	log, err := os.OpenFile(filepath.Join(view.generation.dir, valueFile), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := log.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()
	var dataOffset = int64(valuelog.HeaderSize + len(key))
	if _, err = log.WriteAt([]byte{0}, dataOffset); err != nil {
		t.Fatal(err)
	}
	if err = s.Compact(); !errors.Is(err, valuelog.ErrInvalidRecord) {
		t.Fatalf("compact corrupted data: %v", err)
	}
	if s.live.Load() != view {
		t.Fatal("failed compaction changed the active snapshot")
	}
	entries, err := filepath.Glob(filepath.Join(dir, generationPrefix+"*"))
	if err != nil || len(entries) != 1 || entries[0] != view.generation.dir {
		t.Fatalf("generations after compaction failure: %v, %v", entries, err)
	}
	if _, err = log.WriteAt(value[:1], dataOffset); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, dir)
	assertStoreValue(t, s, key, value)
}

func Test_Store_CompactRequiresKnownCommit(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	var view = s.live.Load()
	var uncertain = errors.New("simulated uncertain index commit")
	view.generation.index.BlockWrites(uncertain)
	if err := s.Compact(); !errors.Is(err, uncertain) || s.live.Load() != view {
		t.Fatalf("compact after uncertain commit: %v", err)
	}
}
