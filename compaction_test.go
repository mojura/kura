package kura

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
			key = append(key, bytes.Repeat([]byte{'k'}, tree.MaxKeySize-len(rootBucketPrefix)-len(key))...)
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
			logLength += uint64(valuelog.HeaderSize + len(rootBucketPrefix) + len(key) + len(value))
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
		if k, _ := it.Next(); k == nil || !bytes.Equal(it.Key(), entry.Key) || !bytes.Equal(it.Value(), entry.Value) {
			t.Fatalf("old snapshot entry %d: %v", i, it.Err())
		}
	}

	if k, _ := it.Next(); k != nil || it.Err() != nil || old.refCount() != 0 || !old.closed.Load() {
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
	var dataOffset = int64(valuelog.HeaderSize + len(rootBucketPrefix) + len(key))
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

	// Pin two cursors on the initial multi-segment generation (> 8 MiB).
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

	// Compact while concurrent Gets run and old cursors keep old generation pinned.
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
		t.Fatalf("old generation refs = %d, want 2 pinned cursors", old.refCount())
	}

	for i, entry := range seed {
		if k, _ := itCompact.Next(); k == nil || !bytes.Equal(itCompact.Key(), entry.Key) || !bytes.Equal(itCompact.Value(), entry.Value) {
			t.Fatalf("pinned cursor across compaction entry %d: %v", i, itCompact.Err())
		}
	}

	if k, _ := itCompact.Next(); k != nil || itCompact.Err() != nil || old.refCount() != 1 || old.closed.Load() {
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

	// Exhaust the remaining cursor on the unlinked generation after reopen.
	for i, entry := range seed {
		if k, _ := itClose.Next(); k == nil || !bytes.Equal(itClose.Key(), entry.Key) || !bytes.Equal(itClose.Value(), entry.Value) {
			t.Fatalf("pinned cursor after Close/reopen entry %d: %v", i, itClose.Err())
		}
	}

	if k, _ := itClose.Next(); k != nil || itClose.Err() != nil || old.refCount() != 0 || !old.closed.Load() {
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

	// Pin two cursors across multi-segment index growth, compaction, and Close.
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

	// Compact while concurrent Gets run and old cursors keep old generation pinned.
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
		t.Fatalf("old generation refs = %d, want 2 pinned cursors", old.refCount())
	}

	var compactedGen = s.live.Load().generation
	if bytesCount := compactedGen.index.Metadata().PageCount * disk.PageSize; bytesCount <= 8<<20 {
		t.Fatalf("compacted index size = %d, want > 8 MiB", bytesCount)
	}
	if _, ok := compactedGen.index.ReadMapped(disk.DataStart); !ok {
		t.Fatal("compacted multi-segment index did not map segment 0")
	}

	for i, entry := range seed {
		if k, _ := itCompact.Next(); k == nil || !bytes.Equal(itCompact.Key(), entry.Key) || !bytes.Equal(itCompact.Value(), entry.Value) {
			t.Fatalf("pinned cursor across index compaction entry %d: %v", i, itCompact.Err())
		}

		if i == 0 {
			// Verify caller-owned slices from mapped index cursor.
			var k, v = itCompact.Key(), itCompact.Value()
			k[0] ^= 0xff
			v[0] ^= 0xff
			assertStoreValue(t, s, seed[1200].Key, want[string(seed[1200].Key)])
		}
	}

	if k, _ := itCompact.Next(); k != nil || itCompact.Err() != nil || old.refCount() != 1 || old.closed.Load() {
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
		if k, _ := itClose.Next(); k == nil || !bytes.Equal(itClose.Key(), entry.Key) || !bytes.Equal(itClose.Value(), entry.Value) {
			t.Fatalf("pinned cursor after Close/reopen entry %d: %v", i, itClose.Err())
		}
	}

	if k, _ := itClose.Next(); k != nil || itClose.Err() != nil || old.refCount() != 0 || !old.closed.Load() {
		t.Fatalf("itClose did not release cleanly: refs=%d, err=%v", old.refCount(), itClose.Err())
	}
}

func Test_Store_CompactConcurrentMutations(t *testing.T) {
	var (
		dir  = t.TempDir()
		s    = openTestStore(t, dir)
		want = make(map[string][]byte)
	)

	// Seed mixed inline and external keys.
	var seed = make([]tree.Mutation, 0, 128)
	for i := range 128 {
		var key = []byte(fmt.Sprintf("k-%03d", i))
		var val = bytes.Repeat([]byte{byte(i + 1)}, 32)
		if i%2 == 1 {
			val = bytes.Repeat([]byte{byte(i + 1)}, 512)
		}
		seed = append(seed, tree.Mutation{Key: key, Value: val})
		want[string(key)] = bytes.Clone(val)
	}

	if err := s.write(seed); err != nil {
		t.Fatal(err)
	}

	var (
		inPhase2 = make(chan struct{})
		release  = make(chan struct{})
		done     = make(chan error, 1)
		oldGen   = s.live.Load().generation
	)

	s.compactHook = func() error {
		close(inPhase2)
		<-release
		return nil
	}

	go func() {
		done <- s.Compact()
	}()

	<-inPhase2

	// While Phase 2 is blocked, writes must complete without pausing.
	// 1. Overwrite inline -> external and mutate caller buffer after Put.
	var k0 = []byte("k-000")
	var v0 = bytes.Repeat([]byte{0xa1}, 512)
	if err := s.Put(k0, v0); err != nil {
		t.Fatal(err)
	}
	want["k-000"] = bytes.Clone(v0)
	v0[0] ^= 0xff

	// 2. Overwrite external -> inline.
	var v1 = []byte("now-inline")
	if err := s.Put([]byte("k-001"), v1); err != nil {
		t.Fatal(err)
	}
	want["k-001"] = bytes.Clone(v1)

	// 3. Multiple overwrites of the same key (exercise delta coalescing).
	for rev := byte(1); rev <= 5; rev++ {
		var v = bytes.Repeat([]byte{rev}, 512)
		if err := s.Put([]byte("k-002"), v); err != nil {
			t.Fatal(err)
		}
		want["k-002"] = bytes.Clone(v)
	}

	// 4. Delete pre-existing inline and external keys.
	if err := s.Delete([]byte("k-004")); err != nil {
		t.Fatal(err)
	}
	delete(want, "k-004")
	if err := s.Delete([]byte("k-005")); err != nil {
		t.Fatal(err)
	}
	delete(want, "k-005")

	// 5. Delete then re-Put a pre-existing key.
	if err := s.Delete([]byte("k-006")); err != nil {
		t.Fatal(err)
	}
	var reborn = bytes.Repeat([]byte{0xb7}, 512)
	if err := s.Put([]byte("k-006"), reborn); err != nil {
		t.Fatal(err)
	}
	want["k-006"] = reborn

	// 6. Put then Delete a brand new key.
	if err := s.Put([]byte("temp-new"), bytes.Repeat([]byte{0xcc}, 512)); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete([]byte("temp-new")); err != nil {
		t.Fatal(err)
	}

	// 7. Batch write with new keys and deletes.
	var batch = []tree.Mutation{
		{Key: []byte("new-inline"), Value: []byte("hello")},
		{Key: []byte("new-ext"), Value: bytes.Repeat([]byte{0xdd}, 1024)},
		{Key: []byte("k-010"), Remove: true},
	}

	if err := s.write(batch); err != nil {
		t.Fatal(err)
	}
	want["new-inline"] = []byte("hello")
	want["new-ext"] = bytes.Repeat([]byte{0xdd}, 1024)
	delete(want, "k-010")

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("Compact failed: %v", err)
	}
	if s.live.Load().generation == oldGen {
		t.Fatal("Compact did not swap to a new generation")
	}

	assertStoreContents(t, s, want)

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewStoreWithOptions(dir, Options{VerifyValueChecksum: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := reopened.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	assertStoreContents(t, reopened, want)
}

func Test_Store_CompactConcurrentCallsSerialized(t *testing.T) {
	var (
		dir  = t.TempDir()
		s    = openTestStore(t, dir)
		want = make(map[string][]byte)
		mu   sync.Mutex
	)

	for i := range 64 {
		var key = []byte(fmt.Sprintf("ser-%03d", i))
		var val = bytes.Repeat([]byte{byte(i)}, 512)
		if err := s.Put(key, val); err != nil {
			t.Fatal(err)
		}
		want[string(key)] = val
	}

	var (
		stop = make(chan struct{})
		wg   sync.WaitGroup
		errs = make(chan error, 8)
	)

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				var key = []byte(fmt.Sprintf("ser-%03d", i%64))
				var val = bytes.Repeat([]byte{byte(i + 1)}, 64+((i%2)*512))
				if err := s.Put(key, val); err != nil {
					errs <- err
					return
				}
				mu.Lock()
				want[string(key)] = val
				mu.Unlock()
			}
		}
	}()

	var compactWG sync.WaitGroup
	for range 4 {
		compactWG.Add(1)
		go func() {
			defer compactWG.Done()
			if err := s.Compact(); err != nil {
				errs <- err
			}
		}()
	}

	compactWG.Wait()
	close(stop)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	assertStoreContents(t, s, want)
}

func Test_Store_CompactCloseWhileRebuilding(t *testing.T) {
	var (
		dir      = t.TempDir()
		s        = openTestStore(t, dir)
		want     = make(map[string][]byte)
		inPhase2 = make(chan struct{})
		done     = make(chan error, 1)
	)

	for i := range 64 {
		var key = []byte(fmt.Sprintf("close-%03d", i))
		var val = bytes.Repeat([]byte{byte(i + 1)}, 512)
		if err := s.Put(key, val); err != nil {
			t.Fatal(err)
		}
		want[string(key)] = val
	}

	var old = s.live.Load().generation
	s.compactHook = func() error {
		close(inPhase2)
		var deadline = time.Now().Add(5 * time.Second)
		for !s.closing.Load() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}

		return nil
	}

	go func() {
		done <- s.Compact()
	}()

	<-inPhase2
	if err := s.Close(); err != nil {
		t.Fatalf("Close during Compact: %v", err)
	}
	if err := <-done; !errors.Is(err, ErrClosed) {
		t.Fatalf("Compact during Close: got %v, want ErrClosed", err)
	}
	if !old.closed.Load() || old.refCount() != 0 {
		t.Fatalf("old generation not closed cleanly: closed=%v, refs=%d", old.closed.Load(), old.refCount())
	}

	entries, err := filepath.Glob(filepath.Join(dir, generationPrefix+"*"))
	if err != nil || len(entries) != 1 || entries[0] != old.dir {
		t.Fatalf("generations after Close during Compact: %v, %v", entries, err)
	}
	manifests, err := filepath.Glob(filepath.Join(dir, ".current-*"))
	if err != nil || len(manifests) != 0 {
		t.Fatalf("leftover temp manifests after Close during Compact: %v, %v", manifests, err)
	}

	reopened := openTestStore(t, dir)
	assertStoreContents(t, reopened, want)
}

func Test_Store_CompactPhase2ErrorLeavesStoreHealthy(t *testing.T) {
	var (
		dir     = t.TempDir()
		s       = openTestStore(t, dir)
		want    = make(map[string][]byte)
		wantErr = io.ErrUnexpectedEOF
	)

	for i := range 32 {
		var key = []byte(fmt.Sprintf("err-%03d", i))
		var val = bytes.Repeat([]byte{byte(i + 1)}, 512)
		if err := s.Put(key, val); err != nil {
			t.Fatal(err)
		}
		want[string(key)] = val
	}

	var oldView = s.live.Load()
	s.compactHook = func() error {
		if err := s.Put([]byte("during-failed-compact"), []byte("kept")); err != nil {
			return err
		}
		want["during-failed-compact"] = []byte("kept")
		return wantErr
	}

	if err := s.Compact(); !errors.Is(err, wantErr) {
		t.Fatalf("Compact phase 2 error: got %v, want %v", err, wantErr)
	}
	if s.live.Load().generation != oldView.generation {
		t.Fatal("failed compaction replaced live generation")
	}

	entries, err := filepath.Glob(filepath.Join(dir, generationPrefix+"*"))
	if err != nil || len(entries) != 1 || entries[0] != oldView.generation.dir {
		t.Fatalf("generations after failed compaction: %v, %v", entries, err)
	}
	manifests, err := filepath.Glob(filepath.Join(dir, ".current-*"))
	if err != nil || len(manifests) != 0 {
		t.Fatalf("leftover temp manifests after failed compaction: %v, %v", manifests, err)
	}

	// Store must remain completely healthy and writable.
	if err = s.Put([]byte("after-failed-compact"), bytes.Repeat([]byte{0xee}, 512)); err != nil {
		t.Fatalf("Put after failed compaction: %v", err)
	}
	want["after-failed-compact"] = bytes.Repeat([]byte{0xee}, 512)
	s.compactHook = nil
	if err = s.Compact(); err != nil {
		t.Fatalf("subsequent Compact failed: %v", err)
	}
	assertStoreContents(t, s, want)

	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTestStore(t, dir)
	assertStoreContents(t, reopened, want)
}

func Test_Store_MixedConcurrentStress(t *testing.T) {
	const keyCount = 256
	var (
		dir = t.TempDir()
		s   = openTestStore(t, dir)
	)

	var seed = make([]tree.Mutation, 0, keyCount)
	for i := range keyCount {
		var key = []byte(fmt.Sprintf("stress-%04d", i))
		var val = bytes.Repeat([]byte{byte(i + 1)}, 32+(i%2)*480)
		seed = append(seed, tree.Mutation{Key: key, Value: val})
	}

	if err := s.write(seed); err != nil {
		t.Fatal(err)
	}

	var (
		stop   atomic.Bool
		wg     sync.WaitGroup
		errCh  = make(chan error, 16)
		report = func(err error) {
			if err != nil {
				stop.Store(true)
				select {
				case errCh <- err:
				default:
				}
			}
		}
	)

	// 4 concurrent View/Get readers.
	for r := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; !stop.Load(); i++ {
				var key = []byte(fmt.Sprintf("stress-%04d", (i*7+id)%keyCount))
				switch i % 2 {
				case 0:
					err := s.View(func(tx *Tx) error {
						val, getErr := tx.Get(key)
						if getErr != nil {
							return getErr
						}
						if len(val) == 0 {
							return fmt.Errorf("empty View value for %q", key)
						}
						return nil
					})
					if err != nil && !errors.Is(err, ErrNotFound) {
						report(err)
						return
					}
				default:
					val, err := s.Get(key)
					if err != nil && !errors.Is(err, ErrNotFound) {
						report(err)
						return
					}
					if err == nil && len(val) == 0 {
						report(fmt.Errorf("empty Get value for %q", key))
						return
					}
				}
			}
		}(r)
	}

	// 2 concurrent Scan cursors.
	for r := range 2 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; !stop.Load(); i++ {
				var start = []byte(fmt.Sprintf("stress-%04d", (i*13+id)%(keyCount-32)))
				var end = []byte(fmt.Sprintf("stress-%04d", (i*13+id)%(keyCount-32)+32))
				it, err := s.Scan(start, end)
				if err != nil {
					report(err)
					return
				}
				for k, v := it.Next(); k != nil; k, v = it.Next() {
					if len(k) == 0 || len(v) == 0 {
						report(fmt.Errorf("empty scan entry"))
						_ = it.Close()
						return
					}
				}

				if err = it.Err(); err != nil {
					report(err)
					return
				}
			}
		}(r)
	}

	// 2 concurrent writers (Put + Delete).
	for w := range 2 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; !stop.Load(); i++ {
				var idx = (i*11 + id*3) % keyCount
				var key = []byte(fmt.Sprintf("stress-%04d", idx))
				switch i % 5 {
				case 0:
					if err := s.Delete(key); err != nil {
						report(err)
						return
					}
				default:
					var val = bytes.Repeat([]byte{byte(i + id + 1)}, 32+((i+id)%2)*480)
					if err := s.Put(key, val); err != nil {
						report(err)
						return
					}
				}
			}
		}(w)
	}

	// Repeated live compactions while reads and writes are active.
	for range 5 {
		if stop.Load() {
			break
		}
		if err := s.Compact(); err != nil {
			report(err)
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	stop.Store(true)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Snapshot final state and verify after Close + reopen.
	var want = make(map[string][]byte)
	it, err := s.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, _ := it.Next(); k != nil; k, _ = it.Next() {
		want[string(it.Key())] = it.Value()
	}

	if err = it.Err(); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := NewStoreWithOptions(dir, Options{VerifyValueChecksum: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := reopened.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	assertStoreContents(t, reopened, want)
}

func Test_Store_CompactPhase2ErrorDisablesAndFreesDeltaLog(t *testing.T) {
	t.Run("corrupt value checksum in oldGen cleans deltaLog", func(t *testing.T) {
		const count = 64
		var (
			dir  = t.TempDir()
			s, _ = NewStoreWithOptions(dir, Options{SyncMode: SyncNone})
			keys = make([][]byte, count)
			vals = make([][]byte, count)
		)

		var seed = make([]tree.Mutation, count)
		for i := range count {
			var prefix = fmt.Sprintf("corrupt-%04d-", i)
			keys[i] = append([]byte(prefix), bytes.Repeat([]byte{'k'}, 100-len(prefix))...)
			vals[i] = bytes.Repeat([]byte{byte(i + 1)}, 512)
			seed[i] = tree.Mutation{Key: keys[i], Value: vals[i]}
		}

		if err := s.write(seed); err != nil {
			_ = s.Close()
			t.Fatal(err)
		}

		var genDir = s.live.Load().generation.dir
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}

		// Corrupt the final key's value record in values.log so Phase 2 fails mid-rebuild.
		var logFile, err = os.OpenFile(filepath.Join(genDir, valueFile), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}

		var info os.FileInfo
		if info, err = logFile.Stat(); err != nil {
			_ = logFile.Close()
			t.Fatal(err)
		}
		_, wErr := logFile.WriteAt([]byte{0xff}, info.Size()-16)
		if err = errors.Join(wErr, logFile.Close()); err != nil {
			t.Fatal(err)
		}

		if s, err = NewStoreWithOptions(dir, Options{SyncMode: SyncNone}); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if closeErr := s.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		}()

		var (
			oldGen     = s.live.Load().generation
			origRead   = oldGen.read
			readNum    atomic.Int64
			writesDone = make(chan struct{})
			deltaErr   error
		)

		// Depth is 2 (1 root branch + 3 leaves): calls 1-2 occur in MakeIterator inside
		// startCompaction; call 3 occurs in dst.rebuild during Phase 2. Spawn concurrent
		// writes on call 1 without blocking the writer, then wait for them on call 3.
		oldGen.read = func(offset uint64) (*disk.Page, error) {
			switch readNum.Add(1) {
			case 1:
				go func() {
					defer close(writesDone)
					var bigVal = bytes.Repeat([]byte{'b'}, 5<<20)
					if putErr := s.Put([]byte("phase2-big"), bigVal); putErr != nil {
						deltaErr = putErr
					}

					var smallDeletes = make([]tree.Mutation, maxRetainedDeltaEntries+128)
					for i := range smallDeletes {
						smallDeletes[i] = tree.Mutation{Key: []byte("absent"), Remove: true}
					}

					if writeErr := s.write(smallDeletes); writeErr != nil && deltaErr == nil {
						deltaErr = writeErr
					}
				}()
			case 3:
				<-writesDone
			}

			return origRead(offset)
		}

		if err = s.Compact(); !errors.Is(err, valuelog.ErrInvalidRecord) {
			<-writesDone
			t.Fatalf("Compact on corrupt value = %v, want %v", err, valuelog.ErrInvalidRecord)
		}
		<-writesDone
		if deltaErr != nil {
			t.Fatalf("concurrent Phase 2 writes failed: %v", deltaErr)
		}

		if s.writer.deltas.active || s.writer.deltas.len() != 0 ||
			cap(s.writer.deltas.buf) != 0 || cap(s.writer.deltas.entries) != 0 ||
			cap(s.writer.deltas.muts) != 0 || cap(s.writer.deltas.order) != 0 {
			t.Fatalf("deltaLog leaked after Phase 2 corruption: active=%t len=%d caps=(%d,%d,%d,%d)",
				s.writer.deltas.active, s.writer.deltas.len(),
				cap(s.writer.deltas.buf), cap(s.writer.deltas.entries),
				cap(s.writer.deltas.muts), cap(s.writer.deltas.order))
		}

		// Subsequent writes must succeed without recording into deltaLog.
		if err = s.Put([]byte("after-abort"), []byte("ok")); err != nil {
			t.Fatal(err)
		}
		if s.writer.deltas.active || s.writer.deltas.len() != 0 {
			t.Fatalf("deltaLog remained active after abort: active=%t len=%d",
				s.writer.deltas.active, s.writer.deltas.len())
		}
	})

	t.Run("phase 3 failure disables and frees deltaLog", func(t *testing.T) {
		var (
			dir          = t.TempDir()
			s, err       = NewStoreWithOptions(dir, Options{SyncMode: SyncNone})
			errUncertain = errors.New("injected phase 3 writable failure")
		)

		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if closeErr := s.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		}()

		if err = s.Put([]byte("seed"), bytes.Repeat([]byte{'s'}, 256)); err != nil {
			t.Fatal(err)
		}

		var oldGen = s.live.Load().generation
		s.compactHook = func() error {
			var muts = make([]tree.Mutation, maxRetainedDeltaEntries+64)
			for i := range muts {
				muts[i] = tree.Mutation{Key: []byte("d"), Remove: true}
			}

			if writeErr := s.write(muts); writeErr != nil {
				return writeErr
			}

			oldGen.index.BlockWrites(errUncertain)
			return nil
		}

		if err = s.Compact(); !errors.Is(err, errUncertain) {
			t.Fatalf("Compact phase 3 failure = %v, want %v", err, errUncertain)
		}
		if s.writer.deltas.active || s.writer.deltas.len() != 0 ||
			cap(s.writer.deltas.buf) != 0 || cap(s.writer.deltas.entries) != 0 ||
			cap(s.writer.deltas.muts) != 0 || cap(s.writer.deltas.order) != 0 {
			t.Fatalf("deltaLog leaked after Phase 3 failure: active=%t len=%d caps=(%d,%d,%d,%d)",
				s.writer.deltas.active, s.writer.deltas.len(),
				cap(s.writer.deltas.buf), cap(s.writer.deltas.entries),
				cap(s.writer.deltas.muts), cap(s.writer.deltas.order))
		}
	})
}

func Test_Store_CompactDeltaCoalescingInvariants(t *testing.T) {
	t.Run("tombstones, insert-delete, delete-put, multi-overwrite, and parallel ApplySorted", func(t *testing.T) {
		const (
			seedCount = 420
			extSize   = 4096
		)

		var (
			dir  = t.TempDir()
			s    = openTestStore(t, dir)
			want = make(map[string][]byte, seedCount)
		)

		var seed = make([]tree.Mutation, seedCount)
		for i := range seedCount {
			var key = []byte(fmt.Sprintf("dc-%04d", i))
			var val = bytes.Repeat([]byte{byte(i + 1)}, 32)
			if i%2 == 1 {
				val = bytes.Repeat([]byte{byte(i + 1)}, 256)
			}
			seed[i] = tree.Mutation{Key: key, Value: val}
			want[string(key)] = val
		}

		if err := s.write(seed); err != nil {
			t.Fatal(err)
		}

		// Record exact Phase 2 delta operations inside compactHook.
		var finalExt = bytes.Repeat([]byte{0x99}, extSize)
		s.compactHook = func() error {
			// 1. Key in snapRoot -> Put(v2) -> Delete (must remove from dst).
			if err := s.Put([]byte("dc-0000"), bytes.Repeat([]byte{0x11}, extSize)); err != nil {
				return err
			}
			if err := s.Delete([]byte("dc-0000")); err != nil {
				return err
			}
			delete(want, "dc-0000")

			// 2. Key inserted and deleted wholly inside Phase 2 (must not appear or bloat dst.values).
			if err := s.Put([]byte("phase2-ephemeral"), bytes.Repeat([]byte{0x22}, 16<<10)); err != nil {
				return err
			}
			if err := s.Delete([]byte("phase2-ephemeral")); err != nil {
				return err
			}

			// 3. Key in snapRoot -> Delete -> Put (must survive with new value).
			if err := s.Delete([]byte("dc-0001")); err != nil {
				return err
			}
			var reborn = bytes.Repeat([]byte{0x33}, 512)
			if err := s.Put([]byte("dc-0001"), reborn); err != nil {
				return err
			}
			want["dc-0001"] = reborn

			// 4. Multi-overwrite on same key (only final external value written to dst.values).
			for rev := byte(1); rev <= 4; rev++ {
				if err := s.Put([]byte("dc-0002"), bytes.Repeat([]byte{rev}, extSize)); err != nil {
					return err
				}
			}

			if err := s.Put([]byte("dc-0002"), finalExt); err != nil {
				return err
			}
			want["dc-0002"] = finalExt

			// 5. Large (>256 unique keys) unsorted batch exercising parallel Editor.ApplySorted.
			var large = make([]tree.Mutation, 0, 320)
			for i := 319; i >= 10; i-- {
				var key = []byte(fmt.Sprintf("dc-%04d", i))
				switch {
				case i%4 == 0:
					large = append(large, tree.Mutation{Key: key, Remove: true})
					delete(want, string(key))
				default:
					var val = []byte(fmt.Sprintf("updated-%04d", i))
					large = append(large, tree.Mutation{Key: key, Value: val})
					want[string(key)] = val
				}
			}

			return s.write(large)
		}

		if err := s.Compact(); err != nil {
			t.Fatal(err)
		}
		s.compactHook = nil

		assertStoreContents(t, s, want)

		// Verify dst.values contains only Phase 2 snapRoot records plus final coalesced external
		// deltas (dc-0001 reborn and final dc-0002), excluding phase2-ephemeral and superseded puts.
		var wantLogSize uint64
		for _, m := range seed {
			if len(m.Value) > valuelog.InlineLimit {
				wantLogSize += uint64(valuelog.HeaderSize + len(rootBucketPrefix) + len(m.Key) + len(m.Value))
			}
		}

		wantLogSize += uint64(valuelog.HeaderSize + len(rootBucketPrefix) + len("dc-0001") + len(want["dc-0001"]))
		wantLogSize += uint64(valuelog.HeaderSize + len(rootBucketPrefix) + len("dc-0002") + len(finalExt))

		if got := s.live.Load().generation.values.Size(); got != wantLogSize {
			t.Fatalf("dst value log size = %d, want %d (coalesced final values only)", got, wantLogSize)
		}

		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		reopened, err := NewStoreWithOptions(dir, Options{VerifyValueChecksum: true})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if closeErr := reopened.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		}()

		assertStoreContents(t, reopened, want)
	})

	t.Run("phase 2 deletes all keys down to root 0", func(t *testing.T) {
		const count = 32
		var (
			dir = t.TempDir()
			s   = openTestStore(t, dir)
		)

		var seed = make([]tree.Mutation, count)
		for i := range count {
			seed[i] = tree.Mutation{
				Key:   []byte(fmt.Sprintf("all-%02d", i)),
				Value: bytes.Repeat([]byte{byte(i + 1)}, 256),
			}
		}

		if err := s.write(seed); err != nil {
			t.Fatal(err)
		}

		s.compactHook = func() error {
			// Overwrite some, insert+delete a new key, and delete every seeded key.
			if err := s.Put([]byte("all-00"), bytes.Repeat([]byte{0xaa}, 512)); err != nil {
				return err
			}
			if err := s.Put([]byte("ephemeral"), bytes.Repeat([]byte{0xbb}, 512)); err != nil {
				return err
			}

			var dels = make([]tree.Mutation, 0, count+1)
			for i := range count {
				dels = append(dels, tree.Mutation{Key: seed[i].Key, Remove: true})
			}

			dels = append(dels, tree.Mutation{Key: []byte("ephemeral"), Remove: true})
			return s.write(dels)
		}

		if err := s.Compact(); err != nil {
			t.Fatal(err)
		}
		s.compactHook = nil

		var view = s.live.Load()
		if view.root != 0 || view.generation.index.Metadata().Root != 0 {
			t.Fatalf("expected empty root=0 after Phase 2 delete-all, got view=%d meta=%d",
				view.root, view.generation.index.Metadata().Root)
		}
		assertStoreContents(t, s, nil)
	})
}

func Test_Store_Compact_FaultAndRacePaths(t *testing.T) {
	t.Run("publish_manifest_sync_error_blocks_writes_and_keeps_old_dir", func(t *testing.T) {
		var (
			dir     = t.TempDir()
			s       = openTestStore(t, dir)
			errSync = errors.New("injected parent dir sync error")
		)

		if err := s.Put([]byte("k1"), []byte("v1")); err != nil {
			t.Fatal(err)
		}

		var oldDir = s.live.Load().generation.dir
		s.publishManifestHook = func(dst *generation, manifest string) (bool, error) {
			var renamed, _ = dst.publishManifest(manifest)
			return renamed, errSync
		}

		var err = s.Compact()
		s.publishManifestHook = nil
		if !errors.Is(err, errSync) {
			t.Fatalf("Compact with manifest sync error = %v, want %v", err, errSync)
		}

		// Subsequent writes are blocked until reopen.
		if err = s.Put([]byte("k2"), []byte("v2")); !errors.Is(err, errSync) {
			t.Fatalf("Put after blocked compaction publication = %v, want %v", err, errSync)
		}

		// Both generations remain on disk when manifest sync fails.
		if _, statErr := os.Stat(oldDir); statErr != nil {
			t.Fatalf("old generation dir removed on uncertain publish: %v", statErr)
		}

		entries, globErr := filepath.Glob(filepath.Join(dir, generationPrefix+"*"))
		if globErr != nil || len(entries) != 2 {
			t.Fatalf("generation count = %d (%v), want 2", len(entries), globErr)
		}

		// Reopening succeeds and preserves committed state.
		if err = s.Close(); err != nil {
			t.Fatal(err)
		}
		var reopened = openTestStore(t, dir)
		assertStoreValue(t, reopened, []byte("k1"), []byte("v1"))
		if err = reopened.Put([]byte("k2"), []byte("v2")); err != nil {
			t.Fatalf("Put after reopen failed: %v", err)
		}
		assertStoreValue(t, reopened, []byte("k2"), []byte("v2"))
	})

	t.Run("apply_compaction_deltas_empty_and_errors", func(t *testing.T) {
		// Empty coalesced deltas is a no-op.
		var (
			dir = t.TempDir()
			s   = openTestStore(t, dir)
			old = s.live.Load().generation
		)

		dst, err := createDetachedGeneration(t.TempDir(), SyncNone)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = dst.discard()
		}()

		root, err := s.applyCompactionDeltas(old, dst, 4096)
		if err != nil || root != 4096 {
			t.Fatalf("applyCompactionDeltas(empty) = (%d, %v), want (4096, nil)", root, err)
		}

		// Delta commit failure returns error.
		var errCommit = errors.New("delta commit fault")
		s.writer.deltas.start()
		s.writer.deltas.recordBatch([]writeRequest{{
			mutations: []tree.Mutation{{Key: []byte("dk"), Value: bytes.Repeat([]byte{'d'}, 128)}},
		}})
		dst.values.SetFaultHooks(func(uint64, []byte) (int, error) {
			return 0, errCommit
		}, nil)
		if _, err = s.applyCompactionDeltas(old, dst, 0); !errors.Is(err, errCommit) {
			t.Fatalf("applyCompactionDeltas(commit error) = %v, want %v", err, errCommit)
		}
		dst.values.SetFaultHooks(nil, nil)
		s.writer.deltas.stop()

		// Delta reclaim failure after overwriting a seeded key in dst.
		var seedStore = openTestStore(t, t.TempDir())
		if err = seedStore.Put([]byte("rk"), []byte("seed-val")); err != nil {
			t.Fatal(err)
		}
		it, err := seedStore.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = it.Close()
		}()

		dstReclaim, err := createDetachedGeneration(t.TempDir(), SyncNone)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = dstReclaim.discard()
		}()

		rebuiltRoot, err := dstReclaim.rebuild(it, nil)
		if err != nil {
			t.Fatal(err)
		}

		var errReclaim = errors.New("reclaim blocked after publish")
		dstReclaim.publishIndex = func(pending disk.PendingCommit) error {
			if pubErr := dstReclaim.index.PublishCommit(pending); pubErr != nil {
				return pubErr
			}

			dstReclaim.index.BlockWrites(errReclaim)
			return nil
		}
		seedStore.writer.deltas.start()
		seedStore.writer.deltas.recordBatch([]writeRequest{{
			mutations: []tree.Mutation{{Key: frameBucketKey(rootBucketPrefix, []byte("rk")), Value: []byte("new-val")}},
		}})
		if _, err = seedStore.applyCompactionDeltas(seedStore.live.Load().generation, dstReclaim, rebuiltRoot); !errors.Is(err, errReclaim) {
			t.Fatalf("applyCompactionDeltas(reclaim error) = %v, want %v", err, errReclaim)
		}
		seedStore.writer.deltas.stop()

		// copyCompactionStreamRefs failure inside finishCompaction when Phase 2 streamed record is corrupted.
		var sCorrupt = openTestStore(t, t.TempDir())
		if err = sCorrupt.Put([]byte("seed"), []byte("ok")); err != nil {
			t.Fatal(err)
		}

		sCorrupt.compactHook = func() error {
			if wErr := sCorrupt.Write([]byte("phase2-corrupt"), func(w io.Writer) error {
				_, writeErr := w.Write(bytes.Repeat([]byte{'c'}, 1024))
				return writeErr
			}); wErr != nil {
				return wErr
			}

			var logPath = filepath.Join(sCorrupt.live.Load().generation.dir, valueFile)
			f, openErr := os.OpenFile(logPath, os.O_RDWR, 0)
			if openErr != nil {
				return openErr
			}
			info, statErr := f.Stat()
			if statErr != nil {
				_ = f.Close()
				return statErr
			}
			_, wErr := f.WriteAt([]byte{0xff}, info.Size()-16)
			return errors.Join(wErr, f.Close())
		}

		if err = sCorrupt.Compact(); !errors.Is(err, valuelog.ErrInvalidRecord) {
			t.Fatalf("Compact with corrupted Phase 2 stream ref = %v, want ErrInvalidRecord", err)
		}
		sCorrupt.compactHook = nil
	})

	t.Run("closing_guards_and_mid_rebuild_race", func(t *testing.T) {
		var sGuards = openTestStore(t, t.TempDir())
		sGuards.closing.Store(true)
		if _, _, _, _, err := sGuards.startCompaction(); !errors.Is(err, ErrClosed) {
			t.Fatalf("startCompaction while closing = %v, want ErrClosed", err)
		}
		if _, _, _, err := sGuards.finishCompaction(nil, 0, ""); !errors.Is(err, ErrClosed) {
			t.Fatalf("finishCompaction while closing = %v, want ErrClosed", err)
		}
		if err := sGuards.Close(); err != nil {
			t.Fatal(err)
		}

		// Race Compact() with Close() during dst.rebuild (>256 keys).
		var (
			dir        = t.TempDir()
			s          = openTestStoreWithOptions(t, dir, Options{SyncMode: SyncNone})
			muts       = make([]tree.Mutation, 320)
			closeErrCh = make(chan error, 1)
			compactCh  = make(chan error, 1)
		)

		for i := range muts {
			muts[i] = tree.Mutation{
				Key:   []byte(fmt.Sprintf("race-%04d", i)),
				Value: bytes.Repeat([]byte{byte(i + 1)}, 32),
			}
		}

		if err := s.write(muts); err != nil {
			t.Fatal(err)
		}

		var (
			oldGen   = s.live.Load().generation
			origRead = oldGen.read
			readNum  atomic.Int64
			closing  sync.Once
		)

		oldGen.read = func(offset uint64) (*disk.Page, error) {
			if readNum.Add(1) == 2 {
				closing.Do(func() {
					go func() {
						closeErrCh <- s.Close()
					}()
				})
				var deadline = time.Now().Add(5 * time.Second)
				for !s.closing.Load() && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
			}
			return origRead(offset)
		}

		go func() {
			compactCh <- s.Compact()
		}()

		if err := <-closeErrCh; err != nil {
			t.Fatalf("Close during rebuild = %v", err)
		}
		if err := <-compactCh; !errors.Is(err, ErrClosed) {
			t.Fatalf("Compact during rebuild Close = %v, want ErrClosed", err)
		}
	})
}
