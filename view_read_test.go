package kura

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

func Test_Store_viewRaw(t *testing.T) {
	var (
		s       = openTestStore(t, t.TempDir())
		entries = buildViewTestEntries(t, s)
	)

	for _, tc := range entries {
		t.Run(tc.name, func(t *testing.T) {
			var called bool
			err := s.viewRaw(frameBucketKey(rootBucketPrefix, tc.key), func(val []byte) error {
				called = true
				if !bytes.Equal(val, tc.value) {
					return fmt.Errorf("value mismatch: got len %d, want %d", len(val), len(tc.value))
				}
				if cap(val) != len(val) {
					return fmt.Errorf("view cap = %d, want %d", cap(val), len(val))
				}

				return nil
			})
			if err != nil {
				t.Fatalf("viewRaw(%s) error: %v", tc.name, err)
			}
			if !called {
				t.Fatalf("viewRaw(%s) did not invoke callback", tc.name)
			}
		})
	}

	t.Run("miss", func(t *testing.T) {
		var called bool
		err := s.viewRaw(frameBucketKey(rootBucketPrefix, []byte("missing-key")), func(val []byte) error {
			called = true
			return nil
		})
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("viewRaw(missing) = %v, want ErrNotFound", err)
		}
		if called {
			t.Fatal("viewRaw(missing) invoked callback")
		}
	})

	t.Run("callback_error", func(t *testing.T) {
		var wantErr = errors.New("callback failure")
		err := s.viewRaw(frameBucketKey(rootBucketPrefix, entries[0].key), func(val []byte) error {
			return wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("viewRaw(callback error) = %v, want %v", err, wantErr)
		}
	})

	t.Run("closed", func(t *testing.T) {
		var closed = openTestStore(t, t.TempDir())
		if err := closed.Put([]byte("k"), []byte("v")); err != nil {
			t.Fatal(err)
		}
		if err := closed.Close(); err != nil {
			t.Fatal(err)
		}

		var called bool
		err := closed.viewRaw(frameBucketKey(rootBucketPrefix, []byte("k")), func(val []byte) error {
			called = true
			return nil
		})
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("viewRaw(closed) = %v, want ErrClosed", err)
		}
		if called {
			t.Fatal("viewRaw(closed) invoked callback")
		}
	})
}

func Test_Store_ViewChecksumCorruption(t *testing.T) {
	for _, mapped := range []bool{false, true} {
		var name = "unmapped"
		if mapped {
			name = "mapped"
		}

		t.Run(name, func(t *testing.T) {
			var (
				dir = t.TempDir()
				key = []byte("corrupt-view-key")
				val = bytes.Repeat([]byte{0x42}, 512)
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

			if err = s.Put(key, val); err != nil {
				t.Fatal(err)
			}
			if mapped {
				fillValueLogSegment(t, s, 4<<20+1024)
			}

			// Corrupt the first external value payload byte in values.log.
			var logPath = filepath.Join(s.live.Load().generation.dir, valueFile)
			var f *os.File
			if f, err = os.OpenFile(logPath, os.O_RDWR, 0); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()

			if _, err = f.WriteAt([]byte{0xff}, int64(valuelog.HeaderSize+len(key))); err != nil {
				t.Fatal(err)
			}

			err = s.viewRaw(frameBucketKey(rootBucketPrefix, key), func(v []byte) error {
				return nil
			})
			if !errors.Is(err, valuelog.ErrInvalidRecord) {
				t.Fatalf("View on corrupted external value = %v, want ErrInvalidRecord", err)
			}

			err = s.Read(key, func(r io.ReadSeeker) error {
				return nil
			})
			if !errors.Is(err, valuelog.ErrInvalidRecord) {
				t.Fatalf("Read on corrupted external value = %v, want ErrInvalidRecord", err)
			}

			it, scanErr := s.Scan(key, nil)
			if scanErr != nil {
				t.Fatal(scanErr)
			}
			defer func() { _ = it.Close() }()

			if k, _ := it.Next(); k != nil {
				t.Fatal("Scan succeeded on corrupted external value")
			}

			if !errors.Is(it.Err(), valuelog.ErrInvalidRecord) {
				t.Fatalf("Scan on corrupted external value = %v, want ErrInvalidRecord", it.Err())
			}
		})
	}
}

func Test_Store_ReadAndSeek(t *testing.T) {
	var (
		s       = openTestStore(t, t.TempDir())
		entries = buildViewTestEntries(t, s)
	)

	for _, tc := range entries {
		t.Run(tc.name, func(t *testing.T) {
			var escaped io.ReadSeeker
			err := s.Read(tc.key, func(r io.ReadSeeker) error {
				escaped = r
				var (
					got []byte
					err error
				)

				if got, err = io.ReadAll(r); err != nil {
					return err
				}
				if !bytes.Equal(got, tc.value) {
					return fmt.Errorf("ReadAll len=%d, want %d", len(got), len(tc.value))
				}

				// Seek back to start.
				pos, err := r.Seek(0, io.SeekStart)
				if err != nil || pos != 0 {
					return fmt.Errorf("SeekStart = (%d, %v), want (0, nil)", pos, err)
				}

				// Seek to end to verify total length.
				endPos, err := r.Seek(0, io.SeekEnd)
				if err != nil || endPos != int64(len(tc.value)) {
					return fmt.Errorf("SeekEnd = (%d, %v), want (%d, nil)", endPos, err, len(tc.value))
				}

				if len(tc.value) > 4 {
					var mid = int64(len(tc.value) / 2)
					if pos, err = r.Seek(mid, io.SeekStart); err != nil || pos != mid {
						return fmt.Errorf("SeekStart(%d) = (%d, %v)", mid, pos, err)
					}

					var one [1]byte
					if _, err = io.ReadFull(r, one[:]); err != nil {
						return err
					}
					if one[0] != tc.value[mid] {
						return fmt.Errorf("byte at %d = %x, want %x", mid, one[0], tc.value[mid])
					}

					if pos, err = r.Seek(-1, io.SeekCurrent); err != nil || pos != mid {
						return fmt.Errorf("SeekCurrent(-1) = (%d, %v), want %d", pos, err, mid)
					}
					if _, err = io.ReadFull(r, one[:]); err != nil {
						return err
					}
					if one[0] != tc.value[mid] {
						return fmt.Errorf("re-read byte at %d = %x, want %x", mid, one[0], tc.value[mid])
					}
				}

				// Negative seek must fail.
				if _, err = r.Seek(-1, io.SeekStart); err == nil {
					return errors.New("expected error for negative seek")
				}

				return nil
			})
			if err != nil {
				t.Fatalf("Read(%s) error: %v", tc.name, err)
			}

			// Escape safety immediately after fn returns.
			var buf [16]byte
			if n, readErr := escaped.Read(buf[:]); n != 0 || !errors.Is(readErr, ErrReaderClosed) {
				t.Fatalf("escaped Read after return = (%d, %v), want (0, ErrReaderClosed)", n, readErr)
			}
			if pos, seekErr := escaped.Seek(0, io.SeekStart); pos != 0 || !errors.Is(seekErr, ErrReaderClosed) {
				t.Fatalf("escaped Seek after return = (%d, %v), want (0, ErrReaderClosed)", pos, seekErr)
			}
		})
	}

	t.Run("miss_and_callback_error", func(t *testing.T) {
		if err := s.Read([]byte("missing"), func(r io.ReadSeeker) error {
			t.Fatal("callback should not run on miss")
			return nil
		}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Read(missing) = %v, want ErrNotFound", err)
		}

		var wantErr = errors.New("read callback failed")
		if err := s.Read(entries[0].key, func(r io.ReadSeeker) error {
			return wantErr
		}); !errors.Is(err, wantErr) {
			t.Fatalf("Read(callback error) = %v, want %v", err, wantErr)
		}
	})

	t.Run("escaped_after_store_close", func(t *testing.T) {
		var (
			closeStore   = openTestStore(t, t.TempDir())
			closeEntries = buildViewTestEntries(t, closeStore)
			escaped      = make([]io.ReadSeeker, 0, len(closeEntries))
		)

		for _, tc := range closeEntries {
			err := closeStore.Read(tc.key, func(r io.ReadSeeker) error {
				escaped = append(escaped, r)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}

		if err := closeStore.Close(); err != nil {
			t.Fatal(err)
		}

		if err := closeStore.Read(closeEntries[0].key, func(r io.ReadSeeker) error {
			t.Fatal("callback should not run on closed store")
			return nil
		}); !errors.Is(err, ErrClosed) {
			t.Fatalf("Read(closed) = %v, want ErrClosed", err)
		}

		var buf [16]byte
		for i, r := range escaped {
			if _, err := r.Read(buf[:]); !errors.Is(err, ErrReaderClosed) {
				t.Fatalf("escaped[%d].Read after Close = %v, want ErrReaderClosed", i, err)
			}
			if _, err := r.Seek(0, io.SeekStart); !errors.Is(err, ErrReaderClosed) {
				t.Fatalf("escaped[%d].Seek after Close = %v, want ErrReaderClosed", i, err)
			}
		}
	})
}

func Test_Store_ViewAndReadConcurrentCompactClose(t *testing.T) {
	var (
		s       = openTestStore(t, t.TempDir())
		entries = buildViewTestEntries(t, s)
		stop    = make(chan struct{})
		wg      sync.WaitGroup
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
					var tc = entries[(id+i)%len(entries)]
					switch i % 2 {
					case 0:
						err := s.viewRaw(frameBucketKey(rootBucketPrefix, tc.key), func(val []byte) error {
							if !bytes.Equal(val, tc.value) {
								return fmt.Errorf("view mismatch for %s", tc.name)
							}
							return nil
						})
						if err != nil && !errors.Is(err, ErrClosed) {
							t.Errorf("concurrent View error: %v", err)
							return
						}
					default:
						err := s.Read(tc.key, func(rd io.ReadSeeker) error {
							got, readErr := io.ReadAll(rd)
							if readErr != nil {
								return readErr
							}
							if !bytes.Equal(got, tc.value) {
								return fmt.Errorf("read mismatch for %s", tc.name)
							}
							return nil
						})
						if err != nil && !errors.Is(err, ErrClosed) {
							t.Errorf("concurrent Read error: %v", err)
							return
						}
					}
				}
			}
		}(r)
	}

	for range 3 {
		if err := s.Compact(); err != nil {
			close(stop)
			wg.Wait()
			t.Fatal(err)
		}
	}

	if err := s.Close(); err != nil {
		close(stop)
		wg.Wait()
		t.Fatal(err)
	}

	close(stop)
	wg.Wait()
}

func Test_Cursor_ViewsAndOwnedCopyContract(t *testing.T) {
	var (
		s       = openTestStore(t, t.TempDir())
		entries = buildViewTestEntries(t, s)
		want    = make(map[string][]byte, len(entries))
	)

	for _, tc := range entries {
		want[string(tc.key)] = tc.value
	}

	it, err := s.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := it.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()

	if it.KeyView() != nil || it.ValueView() != nil || it.Key() != nil || it.Value() != nil {
		t.Fatal("cursor returned non-nil slices before Next")
	}

	var seen int
	for k, _ := it.Next(); k != nil; k, _ = it.Next() {
		var (
			kv = it.KeyView()
			vv = it.ValueView()
		)

		if expected, ok := want[string(kv)]; ok {
			seen++
			if !bytes.Equal(vv, expected) {
				t.Fatalf("ValueView(%q) len=%d, want %d", kv, len(vv), len(expected))
			}
			if cap(kv) != len(kv) || cap(vv) != len(vv) {
				t.Fatalf("view caps = (%d, %d), want (%d, %d)", cap(kv), cap(vv), len(kv), len(vv))
			}

			// Calling Key()/Value() lazily allocates independent cap==len copies.
			var k, v = it.Key(), it.Value()
			if !bytes.Equal(k, kv) || !bytes.Equal(v, vv) {
				t.Fatalf("Key()/Value() mismatch for %q", kv)
			}
			if cap(k) != len(k) || cap(v) != len(v) {
				t.Fatalf("owned caps = (%d, %d), want (%d, %d)", cap(k), cap(v), len(k), len(v))
			}

			if len(k) > 0 {
				k[0] ^= 0xff
				if k[0] == kv[0] {
					t.Fatalf("mutating Key() modified KeyView() for %q", kv)
				}
			}
			if len(v) > 0 {
				v[0] ^= 0xff
				if v[0] == vv[0] {
					t.Fatalf("mutating Value() modified ValueView() for %q", kv)
				}
			}
		}
	}

	if err = it.Err(); err != nil {
		t.Fatal(err)
	}
	if seen != len(entries) {
		t.Fatalf("saw %d entries, want %d", seen, len(entries))
	}
	if it.KeyView() != nil || it.ValueView() != nil || it.Key() != nil || it.Value() != nil {
		t.Fatal("exhausted cursor retained non-nil slices")
	}
}

func Test_ZeroAllocHotPaths(t *testing.T) {
	var (
		s       = openTestStore(t, t.TempDir())
		entries = buildViewTestEntries(t, s)
	)

	var (
		inlineEntry   viewTestEntry
		mappedEntry   viewTestEntry
		unmappedEntry viewTestEntry
	)

	for _, tc := range entries {
		switch tc.name {
		case "inline":
			inlineEntry = tc
		case "mapped_external":
			mappedEntry = tc
		case "unmapped_tail":
			unmappedEntry = tc
		}
	}

	var assertZeroAllocs = func(name string, fn func()) {
		t.Helper()
		// Warm up caches and scratch pools.
		fn()
		fn()
		if allocs := testing.AllocsPerRun(100, fn); allocs != 0 {
			t.Errorf("%s allocated %.2f allocs/op, want 0", name, allocs)
		}
	}

	assertZeroAllocs("viewRaw/inline", func() {
		var stackBuf [bucketKeyStackSize]byte
		if err := s.viewRaw(joinPrefix(&stackBuf, rootBucketPrefix, inlineEntry.key), func(val []byte) error {
			if len(val) != len(inlineEntry.value) {
				t.Fatal("bad len")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	assertZeroAllocs("viewRaw/mapped_external", func() {
		var stackBuf [bucketKeyStackSize]byte
		if err := s.viewRaw(joinPrefix(&stackBuf, rootBucketPrefix, mappedEntry.key), func(val []byte) error {
			if len(val) != len(mappedEntry.value) {
				t.Fatal("bad len")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	assertZeroAllocs("viewRaw/unmapped_tail", func() {
		var stackBuf [bucketKeyStackSize]byte
		if err := s.viewRaw(joinPrefix(&stackBuf, rootBucketPrefix, unmappedEntry.key), func(val []byte) error {
			if len(val) != len(unmappedEntry.value) {
				t.Fatal("bad len")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	assertZeroAllocs("viewRaw/miss", func() {
		var stackBuf [bucketKeyStackSize]byte
		if err := s.viewRaw(joinPrefix(&stackBuf, rootBucketPrefix, []byte("absent-zero-alloc-key")), func(val []byte) error {
			t.Fatal("unexpected hit")
			return nil
		}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("got %v, want ErrNotFound", err)
		}
	})

	// Verify steady-state Cursor.Next + KeyView + ValueView is 0 allocs/step.
	t.Run("CursorView/steady_state", func(t *testing.T) {
		var (
			scanStore = openTestStore(t, t.TempDir())
			batch     = make([]tree.Mutation, 0, 128)
			valInline = bytes.Repeat([]byte{0x11}, 32)
			valExt    = bytes.Repeat([]byte{0x22}, 512)
		)

		for i := range 128 {
			var v = valInline
			if i%2 == 1 {
				v = valExt
			}
			batch = append(batch, tree.Mutation{Key: []byte(fmt.Sprintf("k%04d", i)), Value: v})
		}

		if err := scanStore.write(batch); err != nil {
			t.Fatal(err)
		}

		// Warm page cache before measuring cursor step allocations.
		warm, err := scanStore.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, _ := warm.Next(); k != nil; k, _ = warm.Next() {
			_ = warm.KeyView()
			_ = warm.ValueView()
		}

		if err = warm.Close(); err != nil {
			t.Fatal(err)
		}

		it, err := scanStore.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = it.Close() }()

		// Advance past the first inline and first external entry so it.scratch is warmed.
		for range 2 {
			if k, _ := it.Next(); k == nil {
				t.Fatalf("warmup Next failed: %v", it.Err())
			}
		}

		var total int
		allocs := testing.AllocsPerRun(1, func() {
			for k, v := it.Next(); k != nil; k, v = it.Next() {
				total += len(k) + len(v)
			}
		})
		if err = it.Err(); err != nil {
			t.Fatal(err)
		}
		if total == 0 {
			t.Fatal("expected non-zero bytes scanned")
		}
		if allocs != 0 {
			t.Errorf("steady-state Cursor Next+KeyView+ValueView allocated %.2f allocs, want 0", allocs)
		}
	})
}

type viewTestEntry struct {
	name  string
	key   []byte
	value []byte
}

func buildViewTestEntries(t *testing.T, s *Store) (entries []viewTestEntry) {
	t.Helper()
	var (
		emptyKey  = []byte("a-empty")
		inlineKey = []byte("b-inline")
		inlineVal = bytes.Repeat([]byte{0x1a}, 32)
		mappedKey = []byte("c-mapped-ext")
		mappedVal = makePattern(512, 0x2b)
		crossKey  = []byte("d-cross-seg")
		crossVal  = makePattern(512, 0x3c)
		largeKey  = []byte("e-large-ext")
		largeVal  = makePattern(80<<10, 0x4d)
		tailKey   = []byte("f-unmapped-tail")
		tailVal   = makePattern(512, 0x5e)
	)

	if err := s.write([]tree.Mutation{
		{Key: emptyKey, Value: []byte{}},
		{Key: inlineKey, Value: inlineVal},
		{Key: mappedKey, Value: mappedVal},
	}); err != nil {
		t.Fatal(err)
	}

	// Pad value log to just before 4 MiB so crossKey spans the 4 MiB segment boundary.
	const segmentSize = 4 << 20
	fillValueLogSegment(t, s, segmentSize-20)
	if err := s.Put(crossKey, crossVal); err != nil {
		t.Fatal(err)
	}

	// Write a >64 KiB record (always unmapped) and a tail record in segment 1 (<8 MiB).
	if err := s.write([]tree.Mutation{
		{Key: largeKey, Value: largeVal},
		{Key: tailKey, Value: tailVal},
	}); err != nil {
		t.Fatal(err)
	}

	return []viewTestEntry{
		{name: "empty_inline", key: emptyKey, value: []byte{}},
		{name: "inline", key: inlineKey, value: inlineVal},
		{name: "mapped_external", key: mappedKey, value: mappedVal},
		{name: "cross_segment", key: crossKey, value: crossVal},
		{name: "large_external", key: largeKey, value: largeVal},
		{name: "unmapped_tail", key: tailKey, value: tailVal},
	}
}

func fillValueLogSegment(t *testing.T, s *Store, target uint64) {
	t.Helper()
	const (
		keyPrefix = "z-pad-"
		minRecord = uint64(valuelog.HeaderSize + len(keyPrefix) + 6 + valuelog.InlineLimit + 1)
		maxChunk  = uint64(64 << 10)
	)

	var (
		g   = s.live.Load().generation
		seq int
	)

	for g.values.Size() < target {
		var remaining = target - g.values.Size()
		var recordBytes = remaining
		if recordBytes > maxChunk {
			recordBytes = min(maxChunk, remaining-minRecord)
		}

		var key = []byte(fmt.Sprintf("%s%06d", keyPrefix, seq))
		seq++
		var valLen = int(recordBytes) - valuelog.HeaderSize - len(key)
		if valLen <= valuelog.InlineLimit {
			break
		}
		if err := s.Put(key, bytes.Repeat([]byte{'p'}, valLen)); err != nil {
			t.Fatal(err)
		}
	}
}

func makePattern(n int, seed byte) (out []byte) {
	out = make([]byte, n)
	for i := range out {
		out[i] = byte((int(seed) + i) % 251)
	}

	return out
}
