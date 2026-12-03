package kura

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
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
			if old.refCount() != 1 || old.closed.Load() {
				t.Fatal("old snapshot did not keep the unlinked generation pinned")
			}
		}
		if !it.Next() || !bytes.Equal(it.Key(), entry.Key) || !bytes.Equal(it.Value(), entry.Value) {
			t.Fatalf("old snapshot entry %d: %v", i, it.Err())
		}
	}

	if it.Next() || it.Err() != nil || old.refCount() != 0 || !old.closed.Load() {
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

func Test_Store_MultiSegmentConcurrentLifecycle(t *testing.T) {
	const (
		seedCount  = 280
		growCount  = 160
		valueBytes = 32 << 10
	)

	var (
		dir  = t.TempDir()
		want = make(map[string][]byte, seedCount+growCount)
	)

	s, err := NewStoreWithOptions(dir, Options{VerifyValueChecksum: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	var seed = make([]tree.Mutation, 0, seedCount)
	for i := range seedCount {
		var key = []byte(fmt.Sprintf("seed-%04d", i))
		var value = bytes.Repeat([]byte{byte(i + 1)}, valueBytes)
		seed = append(seed, tree.Mutation{Key: key, Value: value})
		want[string(key)] = value
	}

	if err = s.write(seed); err != nil {
		t.Fatal(err)
	}

	// Pin two iterators on the initial multi-segment generation (> 8 MiB).
	itCompact, err := s.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := itCompact.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	itClose, err := s.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := itClose.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	var old = s.live.Load().generation
	if old.values.Size() <= 8<<20 {
		t.Fatalf("initial multi-segment log size = %d, want > 8 MiB", old.values.Size())
	}

	// Read concurrently while the writer grows across a third 4 MiB segment.
	var (
		stop    = make(chan struct{})
		wg      sync.WaitGroup
		writeCh = make(chan error, 1)
	)

	for r := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
					var idx = (i + id) % seedCount
					var key = seed[idx].Key
					got, getErr := s.Get(key)
					if getErr != nil || !bytes.Equal(got, seed[idx].Value) {
						t.Errorf("concurrent Get(%q): len=%d, err=%v", key, len(got), getErr)
						return
					}
				}
			}
		}(r)
	}

	go func() {
		var growErr error
		for batchStart := 0; batchStart < growCount; batchStart += 32 {
			var batch = make([]tree.Mutation, 0, 32)
			for j := batchStart; j < min(batchStart+32, growCount); j++ {
				var key = []byte(fmt.Sprintf("grow-%04d", j))
				var value = bytes.Repeat([]byte{byte(j + 17)}, valueBytes)
				batch = append(batch, tree.Mutation{Key: key, Value: value})
			}

			if growErr = s.write(batch); growErr != nil {
				break
			}
		}

		writeCh <- growErr
	}()

	err = <-writeCh
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	for i := range growCount {
		var key = []byte(fmt.Sprintf("grow-%04d", i))
		want[string(key)] = bytes.Repeat([]byte{byte(i + 17)}, valueBytes)
	}

	// Overwrite a subset so compaction produces a smaller multi-segment generation.
	var updates = make([]tree.Mutation, 0, 80)
	for i := 0; i < 80; i++ {
		var key = seed[i].Key
		var value = bytes.Repeat([]byte{0xee}, valueBytes)
		updates = append(updates, tree.Mutation{Key: key, Value: value})
		want[string(key)] = value
	}

	if err = s.write(updates); err != nil {
		t.Fatal(err)
	}
	if old.values.Size() <= 12<<20 {
		t.Fatalf("grown multi-segment log size = %d, want > 12 MiB", old.values.Size())
	}

	// Compact while concurrent Gets run and old iterators keep old generation pinned.
	stop = make(chan struct{})
	for r := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
					var idx = (i + id) % seedCount
					var key = seed[idx].Key
					got, getErr := s.Get(key)
					if getErr != nil || !bytes.Equal(got, want[string(key)]) {
						t.Errorf("compaction Get(%q): len=%d, err=%v", key, len(got), getErr)
						return
					}
				}
			}
		}(r)
	}

	err = s.Compact()
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(old.dir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("obsolete generation remains after Compact: %v", statErr)
	}
	if old.refCount() != 2 || old.closed.Load() {
		t.Fatalf("old generation refs = %d, want 2 pinned iterators", old.refCount())
	}

	for i, entry := range seed {
		if !itCompact.Next() || !bytes.Equal(itCompact.Key(), entry.Key) || !bytes.Equal(itCompact.Value(), entry.Value) {
			t.Fatalf("pinned iterator across compaction entry %d: %v", i, itCompact.Err())
		}
	}
	if itCompact.Next() || itCompact.Err() != nil || old.refCount() != 1 || old.closed.Load() {
		t.Fatalf("itCompact did not release cleanly: refs=%d, err=%v", old.refCount(), itCompact.Err())
	}

	// Close the store while itClose still pins the unlinked multi-segment generation.
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if old.refCount() != 1 || old.closed.Load() {
		t.Fatalf("old generation refs after Close = %d, want 1", old.refCount())
	}

	// Reopen the compacted multi-segment store and verify reads and writes.
	reopened, err := NewStoreWithOptions(dir, Options{VerifyValueChecksum: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := reopened.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	if err = reopened.Put([]byte("after-reopen"), bytes.Repeat([]byte{0xaa}, 512)); err != nil {
		t.Fatal(err)
	}
	want["after-reopen"] = bytes.Repeat([]byte{0xaa}, 512)
	assertStoreValue(t, reopened, seed[0].Key, want[string(seed[0].Key)])
	assertStoreValue(t, reopened, []byte("grow-0159"), want["grow-0159"])
	assertStoreValue(t, reopened, []byte("after-reopen"), want["after-reopen"])

	// Exhaust the remaining iterator on the unlinked generation after reopen.
	for i, entry := range seed {
		if !itClose.Next() || !bytes.Equal(itClose.Key(), entry.Key) || !bytes.Equal(itClose.Value(), entry.Value) {
			t.Fatalf("pinned iterator after Close/reopen entry %d: %v", i, itClose.Err())
		}
	}
	if itClose.Next() || itClose.Err() != nil || old.refCount() != 0 || !old.closed.Load() {
		t.Fatalf("itClose did not release cleanly: refs=%d, err=%v", old.refCount(), itClose.Err())
	}
}

func Test_Store_IndexMultiSegmentLifecycle(t *testing.T) {
	const (
		seedCount = 4600
		growCount = 2400
		keyBytes  = 1800
	)

	var (
		dir   = t.TempDir()
		s     = openTestStore(t, dir)
		want  = make(map[string][]byte, seedCount+growCount)
		seed  = make([]tree.Mutation, 0, seedCount)
		value = bytes.Repeat([]byte{0x42}, valuelog.InlineLimit)
	)

	for i := range seedCount {
		var prefix = fmt.Sprintf("idx-seed-%05d-", i)
		var key = append([]byte(prefix), bytes.Repeat([]byte{'s'}, keyBytes-len(prefix))...)
		var v = bytes.Clone(value)
		v[0] = byte(i + 1)
		seed = append(seed, tree.Mutation{Key: key, Value: v})
		want[string(key)] = v
	}

	for start := 0; start < len(seed); start += 512 {
		if err := s.write(seed[start:min(start+512, len(seed))]); err != nil {
			t.Fatal(err)
		}
	}

	var initialView = s.live.Load()
	var old = initialView.generation
	if bytesCount := old.index.Metadata().PageCount * disk.PageSize; bytesCount <= 8<<20 {
		t.Fatalf("initial multi-segment index size = %d, want > 8 MiB", bytesCount)
	}
	if _, ok := old.index.ReadMapped(disk.DataStart); !ok {
		t.Fatal("initial index segment 0 is not mapped")
	}
	if _, ok := old.index.ReadMapped(initialView.root); ok {
		t.Fatalf("initial root %d unexpectedly mapped instead of unmapped tail", initialView.root)
	}

	// Verify caller ownership of inline values and keys on mapped index pages.
	gotInline, err := s.Get(seed[0].Key)
	if err != nil || !bytes.Equal(gotInline, seed[0].Value) {
		t.Fatalf("Get mapped inline value: len=%d, err=%v", len(gotInline), err)
	}
	gotInline[0] ^= 0xff
	assertStoreValue(t, s, seed[0].Key, seed[0].Value)

	// Pin two iterators across multi-segment index growth, compaction, and Close.
	itCompact, err := s.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := itCompact.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	itClose, err := s.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := itClose.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	// Grow the index past 12 MiB (3+ segments) while concurrent readers perform Gets.
	var (
		stop    = make(chan struct{})
		wg      sync.WaitGroup
		writeCh = make(chan error, 1)
	)

	for r := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
					var idx = (i*13 + id) % seedCount
					var got, getErr = s.Get(seed[idx].Key)
					if getErr != nil || !bytes.Equal(got, seed[idx].Value) {
						t.Errorf("concurrent Get(%d): len=%d, err=%v", idx, len(got), getErr)
						return
					}
				}
			}
		}(r)
	}

	go func() {
		var growErr error
		for batchStart := 0; batchStart < growCount; batchStart += 256 {
			var batch = make([]tree.Mutation, 0, 256)
			for j := batchStart; j < min(batchStart+256, growCount); j++ {
				var prefix = fmt.Sprintf("idx-grow-%05d-", j)
				var key = append([]byte(prefix), bytes.Repeat([]byte{'g'}, keyBytes-len(prefix))...)
				var v = bytes.Clone(value)
				v[0] = byte(j + 17)
				batch = append(batch, tree.Mutation{Key: key, Value: v})
			}

			if growErr = s.write(batch); growErr != nil {
				break
			}
		}

		writeCh <- growErr
	}()

	err = <-writeCh
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}

	for i := range growCount {
		var prefix = fmt.Sprintf("idx-grow-%05d-", i)
		var key = append([]byte(prefix), bytes.Repeat([]byte{'g'}, keyBytes-len(prefix))...)
		var v = bytes.Clone(value)
		v[0] = byte(i + 17)
		want[string(key)] = v
	}

	if bytesCount := old.index.Metadata().PageCount * disk.PageSize; bytesCount <= 12<<20 {
		t.Fatalf("grown multi-segment index size = %d, want > 12 MiB", bytesCount)
	}

	// Compact while concurrent Gets run and old iterators keep old generation pinned.
	var updates = make([]tree.Mutation, 0, 1200)
	for i := 0; i < 1200; i++ {
		updates = append(updates, tree.Mutation{Key: seed[i].Key, Remove: true})
		delete(want, string(seed[i].Key))
	}

	if err = s.write(updates); err != nil {
		t.Fatal(err)
	}

	stop = make(chan struct{})
	for r := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
					var idx = 1200 + (i*17+id)%(seedCount-1200)
					var got, getErr = s.Get(seed[idx].Key)
					if getErr != nil || !bytes.Equal(got, want[string(seed[idx].Key)]) {
						t.Errorf("compaction Get(%d): len=%d, err=%v", idx, len(got), getErr)
						return
					}
				}
			}
		}(r)
	}

	err = s.Compact()
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(old.dir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("obsolete generation remains after Compact: %v", statErr)
	}
	if old.refCount() != 2 || old.closed.Load() {
		t.Fatalf("old generation refs = %d, want 2 pinned iterators", old.refCount())
	}

	var compactedGen = s.live.Load().generation
	if bytesCount := compactedGen.index.Metadata().PageCount * disk.PageSize; bytesCount <= 8<<20 {
		t.Fatalf("compacted index size = %d, want > 8 MiB", bytesCount)
	}
	if _, ok := compactedGen.index.ReadMapped(disk.DataStart); !ok {
		t.Fatal("compacted multi-segment index did not map segment 0")
	}

	for i, entry := range seed {
		if !itCompact.Next() || !bytes.Equal(itCompact.Key(), entry.Key) || !bytes.Equal(itCompact.Value(), entry.Value) {
			t.Fatalf("pinned iterator across index compaction entry %d: %v", i, itCompact.Err())
		}
		if i == 0 {
			// Verify caller-owned slices from mapped index iterator.
			var k, v = itCompact.Key(), itCompact.Value()
			k[0] ^= 0xff
			v[0] ^= 0xff
			assertStoreValue(t, s, seed[1200].Key, want[string(seed[1200].Key)])
		}
	}

	if itCompact.Next() || itCompact.Err() != nil || old.refCount() != 1 || old.closed.Load() {
		t.Fatalf("itCompact did not release cleanly: refs=%d, err=%v", old.refCount(), itCompact.Err())
	}

	// Close store while itClose still pins unlinked multi-segment generation.
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if old.refCount() != 1 || old.closed.Load() {
		t.Fatalf("old generation refs after Close = %d, want 1", old.refCount())
	}

	reopened := openTestStore(t, dir)
	if err = reopened.Put([]byte("after-reopen-idx"), bytes.Repeat([]byte{0xbb}, valuelog.InlineLimit)); err != nil {
		t.Fatal(err)
	}
	assertStoreValue(t, reopened, seed[1200].Key, want[string(seed[1200].Key)])
	assertStoreValue(t, reopened, []byte("after-reopen-idx"), bytes.Repeat([]byte{0xbb}, valuelog.InlineLimit))

	for i, entry := range seed {
		if !itClose.Next() || !bytes.Equal(itClose.Key(), entry.Key) || !bytes.Equal(itClose.Value(), entry.Value) {
			t.Fatalf("pinned iterator after Close/reopen entry %d: %v", i, itClose.Err())
		}
	}

	if itClose.Next() || itClose.Err() != nil || old.refCount() != 0 || !old.closed.Load() {
		t.Fatalf("itClose did not release cleanly: refs=%d, err=%v", old.refCount(), itClose.Err())
	}
}
