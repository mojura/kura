package kura

import (
	"bytes"
	"container/heap"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

func Test_Store_BulkReplace_Empty(t *testing.T) {
	var (
		dir = t.TempDir()
		s   *Store
		err error
	)

	if s, err = NewStore(dir); err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	defer func() { _ = s.Close() }()

	if err = s.Put([]byte("root-key"), []byte("root-val")); err != nil {
		t.Fatalf("Put() error = %v", err)
	}

	if err = s.Bucket("users").Put([]byte("u1"), bytes.Repeat([]byte("x"), 256)); err != nil {
		t.Fatalf("Bucket.Put() error = %v", err)
	}

	// nil callback is a no-op.
	if err = s.BulkReplace(nil); err != nil {
		t.Fatalf("BulkReplace(nil) error = %v", err)
	}

	var got []byte
	if got, err = s.Get([]byte("root-key")); err != nil || string(got) != "root-val" {
		t.Fatalf("Get(root-key) after BulkReplace(nil) = (%q, %v), want (%q, nil)", got, err, "root-val")
	}

	// Empty callback replaces store with an empty generation.
	if err = s.BulkReplace(func(b *BulkLoader) error {
		return nil
	}); err != nil {
		t.Fatalf("BulkReplace(empty) error = %v", err)
	}

	if _, err = s.Get([]byte("root-key")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(root-key) = %v, want ErrNotFound", err)
	}

	if _, err = s.Bucket("users").Get([]byte("u1")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Bucket(users).Get(u1) = %v, want ErrNotFound", err)
	}

	var has bool
	if has, err = s.HasBuckets(); err != nil || has {
		t.Fatalf("HasBuckets() = (%v, %v), want (false, nil)", has, err)
	}

	if view := s.live.Load(); view == nil || view.root != 0 {
		t.Fatalf("live root after empty BulkReplace = %v, want 0", view)
	}

	if err = s.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
		t.Fatalf("reopen NewStoreWithOptions() error = %v", err)
	}

	if _, err = s.Get([]byte("root-key")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reopened Get(root-key) = %v, want ErrNotFound", err)
	}

	if err = s.Put([]byte("after"), []byte("ok")); err != nil {
		t.Fatalf("Put(after) error = %v", err)
	}

	if got, err = s.Get([]byte("after")); err != nil || string(got) != "ok" {
		t.Fatalf("Get(after) = (%q, %v), want (%q, nil)", got, err, "ok")
	}
}

func Test_Store_BulkReplace_FastPath(t *testing.T) {
	var (
		dir = t.TempDir()
		s   *Store
		err error
	)

	if s, err = NewStore(dir); err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	defer func() { _ = s.Close() }()

	if err = s.Put([]byte("stale"), []byte("gone")); err != nil {
		t.Fatalf("Put(stale) error = %v", err)
	}

	var (
		extRoot   = bytes.Repeat([]byte("R"), 200)
		extNested = bytes.Repeat([]byte("N"), 512)
	)

	if err = s.BulkReplace(func(b *BulkLoader) error {
		var (
			mutKey = []byte("mut-key")
			mutVal = []byte("mut-val")
		)

		if err := b.Put(mutKey, mutVal); err != nil {
			return err
		}

		// Mutate caller buffers immediately after Put to verify ownership copy.
		mutKey[0] = 'X'
		mutVal[0] = 'Y'

		if err := b.Put([]byte{}, []byte{}); err != nil {
			return err
		}

		if err := b.Put([]byte("root-ext"), extRoot); err != nil {
			return err
		}

		if err := b.Bucket("alpha").Put([]byte("k1"), []byte("v1")); err != nil {
			return err
		}

		if err := b.Bucket("beta").Bucket("gamma").Put([]byte("k2"), extNested); err != nil {
			return err
		}

		if err := b.Bucket("beta", "delta").Put([]byte("k3"), []byte("v3")); err != nil {
			return err
		}

		return nil
	}); err != nil {
		t.Fatalf("BulkReplace() error = %v", err)
	}

	verify := func(st *Store) {
		t.Helper()

		if _, err := st.Get([]byte("stale")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get(stale) = %v, want ErrNotFound", err)
		}

		assertGetEqual(t, st, nil, []byte{}, []byte{})
		assertGetEqual(t, st, nil, []byte("mut-key"), []byte("mut-val"))
		assertGetEqual(t, st, nil, []byte("root-ext"), extRoot)
		assertGetEqual(t, st, []string{"alpha"}, []byte("k1"), []byte("v1"))
		assertGetEqual(t, st, []string{"beta", "gamma"}, []byte("k2"), extNested)
		assertGetEqual(t, st, []string{"beta", "delta"}, []byte("k3"), []byte("v3"))

		var has bool
		if has, err = st.HasBuckets(); err != nil || !has {
			t.Fatalf("HasBuckets() = (%v, %v), want (true, nil)", has, err)
		}

		var rootKeys []string
		var c *Cursor
		if c, err = st.Scan(nil, nil); err != nil {
			t.Fatalf("Scan() error = %v", err)
		}
		defer func() { _ = c.Close() }()

		for k, _ := c.Next(); k != nil; k, _ = c.Next() {
			rootKeys = append(rootKeys, string(k))
		}

		if err = c.Err(); err != nil {
			t.Fatalf("Cursor.Err() = %v", err)
		}

		var wantRoot = []string{"", "mut-key", "root-ext"}
		if !slices.Equal(rootKeys, wantRoot) {
			t.Fatalf("root scan keys = %v, want %v", rootKeys, wantRoot)
		}

		var bc *BucketCursor
		if bc, err = st.BucketCursor(); err != nil {
			t.Fatalf("BucketCursor() error = %v", err)
		}
		defer func() { _ = bc.Close() }()

		var topBuckets []string
		for name, _ := bc.First(); name != nil; name, _ = bc.Next() {
			topBuckets = append(topBuckets, string(name))
		}

		if err = bc.Err(); err != nil {
			t.Fatalf("BucketCursor.Err() = %v", err)
		}

		var wantTop = []string{"alpha", "beta"}
		if !slices.Equal(topBuckets, wantTop) {
			t.Fatalf("top buckets = %v, want %v", topBuckets, wantTop)
		}

		var subBuckets []string
		if err = st.Bucket("beta").ScanBuckets(func(name string, _ *Bucket) error {
			subBuckets = append(subBuckets, name)
			return nil
		}); err != nil {
			t.Fatalf("ScanBuckets(beta) error = %v", err)
		}

		slices.Sort(subBuckets)
		var wantSub = []string{"delta", "gamma"}
		if !slices.Equal(subBuckets, wantSub) {
			t.Fatalf("beta sub-buckets = %v, want %v", subBuckets, wantSub)
		}
	}

	verify(s)

	if err = s.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
		t.Fatalf("reopen error = %v", err)
	}

	verify(s)
	assertCleanSingleGenerationDir(t, dir)
}

func Test_Store_BulkReplace_MultiRunSpill(t *testing.T) {
	var (
		dir = t.TempDir()
		s   *Store
		err error
	)

	if s, err = NewStore(dir); err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	defer func() { _ = s.Close() }()

	const totalKeys = 5000
	var (
		rng      = rand.New(rand.NewPCG(42, 99))
		order    = rng.Perm(totalKeys)
		buckets  = [][]string{nil, {"users"}, {"posts"}, {"idx", "by-tag"}, {"idx", "by-time"}}
		expected = make(map[string][]byte, totalKeys)
	)

	// SortBufferBytes of 4096 forces > 100 spill files, exercising both
	// single-pass and multi-pass (> bulkMergeFanIn=64) external merge sort.
	if err = s.BulkReplaceWithOptions(BulkOptions{SortBufferBytes: 4096}, func(b *BulkLoader) error {
		for _, i := range order {
			var (
				bktPath = buckets[i%len(buckets)]
				key     = fmt.Appendf(nil, "k-%06d", i)
				val     []byte
			)

			switch i % 3 {
			case 0:
				val = fmt.Appendf(nil, "inline-%06d", i)
			case 1:
				val = bytes.Repeat([]byte{byte('a' + (i % 26))}, 128+(i%256))
			default:
				val = nil
			}

			var fullKey string
			switch len(bktPath) {
			case 0:
				fullKey = "root:" + string(key)
				if err := b.Put(key, val); err != nil {
					return err
				}
			default:
				fullKey = strings.Join(bktPath, "/") + ":" + string(key)
				if err := b.Bucket(bktPath...).Put(key, val); err != nil {
					return err
				}
			}

			expected[fullKey] = val
		}

		return nil
	}); err != nil {
		t.Fatalf("BulkReplaceWithOptions() error = %v", err)
	}

	verify := func(st *Store) {
		t.Helper()

		for i := range totalKeys {
			var (
				bktPath = buckets[i%len(buckets)]
				key     = fmt.Appendf(nil, "k-%06d", i)
				fullKey string
			)

			switch len(bktPath) {
			case 0:
				fullKey = "root:" + string(key)
			default:
				fullKey = strings.Join(bktPath, "/") + ":" + string(key)
			}

			assertGetEqual(t, st, bktPath, key, expected[fullKey])
		}

		var bc *BucketCursor
		if bc, err = st.BucketCursor(); err != nil {
			t.Fatalf("BucketCursor() error = %v", err)
		}
		defer func() { _ = bc.Close() }()

		var top []string
		for name, _ := bc.First(); name != nil; name, _ = bc.Next() {
			top = append(top, string(name))
		}

		if err = bc.Err(); err != nil {
			t.Fatalf("BucketCursor.Err() = %v", err)
		}

		var wantTop = []string{"idx", "posts", "users"}
		if !slices.Equal(top, wantTop) {
			t.Fatalf("top buckets = %v, want %v", top, wantTop)
		}

		var idxBC *BucketCursor
		if idxBC, err = st.Bucket("idx").BucketCursor(); err != nil {
			t.Fatalf("Bucket(idx).BucketCursor() error = %v", err)
		}
		defer func() { _ = idxBC.Close() }()

		var idxSubs []string
		for name, _ := idxBC.First(); name != nil; name, _ = idxBC.Next() {
			idxSubs = append(idxSubs, string(name))
		}

		if err = idxBC.Err(); err != nil {
			t.Fatalf("idx BucketCursor.Err() = %v", err)
		}

		var wantIdx = []string{"by-tag", "by-time"}
		if !slices.Equal(idxSubs, wantIdx) {
			t.Fatalf("idx sub-buckets = %v, want %v", idxSubs, wantIdx)
		}
	}

	verify(s)
	assertCleanSingleGenerationDir(t, dir)

	if err = s.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
		t.Fatalf("reopen error = %v", err)
	}

	verify(s)
}

func Test_Store_BulkReplace_DuplicateOverwrites(t *testing.T) {
	type testcase struct {
		name            string
		sortBufferBytes int64
	}

	var tests = []testcase{
		{name: "in-memory", sortBufferBytes: 64 << 20},
		{name: "spilled-runs", sortBufferBytes: 512},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				dir = t.TempDir()
				s   *Store
				err error
			)

			if s, err = NewStoreWithOptions(dir, Options{DisableAutoCompact: true}); err != nil {
				t.Fatalf("NewStoreWithOptions() error = %v", err)
			}
			defer func() { _ = s.Close() }()

			var (
				extOld1  = bytes.Repeat([]byte("A"), 120)
				extNew1  = bytes.Repeat([]byte("B"), 140)
				extOld2  = bytes.Repeat([]byte("C"), 160)
				extNew3  = bytes.Repeat([]byte("D"), 180)
				wantDead uint64
			)

			if err = s.BulkReplaceWithOptions(BulkOptions{SortBufferBytes: tt.sortBufferBytes}, func(b *BulkLoader) error {
				// 1. inline -> inline
				if err := b.Put([]byte("dup-ii"), []byte("first")); err != nil {
					return err
				}

				// 2. external -> external
				if err := b.Put([]byte("dup-ee"), extOld1); err != nil {
					return err
				}
				wantDead += uint64(valuelog.HeaderSize + len(rootBucketPrefix) + len("dup-ee") + len(extOld1))

				// 3. external -> inline
				if err := b.Put([]byte("dup-ei"), extOld2); err != nil {
					return err
				}
				wantDead += uint64(valuelog.HeaderSize + len(rootBucketPrefix) + len("dup-ei") + len(extOld2))

				// 4. inline -> external
				if err := b.Put([]byte("dup-ie"), []byte("short")); err != nil {
					return err
				}

				// Pad with filler keys so spills occur between first and second writes.
				for i := range 60 {
					if err := b.Bucket("pad").Put(fmt.Appendf(nil, "p-%03d", i), []byte("filler-val")); err != nil {
						return err
					}
				}

				// Overwrite all 4 keys (last write must win).
				if err := b.Put([]byte("dup-ii"), []byte("second")); err != nil {
					return err
				}

				if err := b.Put([]byte("dup-ee"), extNew1); err != nil {
					return err
				}

				if err := b.Put([]byte("dup-ei"), []byte("now-inline")); err != nil {
					return err
				}

				if err := b.Put([]byte("dup-ie"), extNew3); err != nil {
					return err
				}

				return nil
			}); err != nil {
				t.Fatalf("BulkReplaceWithOptions() error = %v", err)
			}

			assertGetEqual(t, s, nil, []byte("dup-ii"), []byte("second"))
			assertGetEqual(t, s, nil, []byte("dup-ee"), extNew1)
			assertGetEqual(t, s, nil, []byte("dup-ei"), []byte("now-inline"))
			assertGetEqual(t, s, nil, []byte("dup-ie"), extNew3)

			var gotDead = s.live.Load().generation.deadValueBytes.Load()
			if gotDead != wantDead {
				t.Fatalf("deadValueBytes = %d, want %d", gotDead, wantDead)
			}

			if err = s.Close(); err != nil {
				t.Fatalf("Close() error = %v", err)
			}

			if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
				t.Fatalf("reopen error = %v", err)
			}

			if gotDead = s.live.Load().generation.deadValueBytes.Load(); gotDead != wantDead {
				t.Fatalf("reopened deadValueBytes = %d, want %d", gotDead, wantDead)
			}

			assertGetEqual(t, s, nil, []byte("dup-ii"), []byte("second"))
			assertGetEqual(t, s, nil, []byte("dup-ee"), extNew1)
			assertGetEqual(t, s, nil, []byte("dup-ei"), []byte("now-inline"))
			assertGetEqual(t, s, nil, []byte("dup-ie"), extNew3)
		})
	}
}

func Test_Store_BulkReplace_ErrorAndPanicRollback(t *testing.T) {
	var (
		dir = t.TempDir()
		s   *Store
		err error
	)

	if s, err = NewStore(dir); err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	defer func() { _ = s.Close() }()

	if err = s.Put([]byte("keep"), []byte("original")); err != nil {
		t.Fatalf("Put(keep) error = %v", err)
	}

	var (
		boom        = errors.New("callback failed")
		escaped     *BulkLoader
		escapedBkt  *BulkBucket
		oversizeKey = make([]byte, tree.MaxKeySize+1)
	)

	// Error in callback after spilling runs and writing external values.
	err = s.BulkReplaceWithOptions(BulkOptions{SortBufferBytes: 512}, func(b *BulkLoader) error {
		escaped = b
		escapedBkt = b.Bucket("sub")
		if err := b.Put(oversizeKey, []byte("v")); !errors.Is(err, ErrKeyTooLarge) {
			t.Fatalf("Put(oversize) = %v, want ErrKeyTooLarge", err)
		}

		for i := range 50 {
			if err := b.Put(fmt.Appendf(nil, "tmp-%03d", i), bytes.Repeat([]byte("z"), 100)); err != nil {
				return err
			}
		}

		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("BulkReplace(error) = %v, want %v", err, boom)
	}

	// Escaped loader and bucket must return ErrClosed.
	if err = escaped.Put([]byte("x"), []byte("y")); !errors.Is(err, ErrClosed) {
		t.Fatalf("escaped BulkLoader.Put() = %v, want ErrClosed", err)
	}

	if err = escapedBkt.Put([]byte("x"), []byte("y")); !errors.Is(err, ErrClosed) {
		t.Fatalf("escaped BulkBucket.Put() = %v, want ErrClosed", err)
	}

	// Nil guards.
	var (
		nilLoader *BulkLoader
		nilBkt    *BulkBucket
	)

	if err = nilLoader.Put([]byte("x"), []byte("y")); !errors.Is(err, ErrClosed) {
		t.Fatalf("nil BulkLoader.Put() = %v, want ErrClosed", err)
	}

	if err = nilBkt.Put([]byte("x"), []byte("y")); !errors.Is(err, ErrClosed) {
		t.Fatalf("nil BulkBucket.Put() = %v, want ErrClosed", err)
	}

	if err = nilBkt.Bucket("sub").Put([]byte("x"), []byte("y")); !errors.Is(err, ErrClosed) {
		t.Fatalf("nil BulkBucket.Bucket().Put() = %v, want ErrClosed", err)
	}

	assertGetEqual(t, s, nil, []byte("keep"), []byte("original"))
	assertCleanSingleGenerationDir(t, dir)

	// Panic in callback after spilling runs and writing external values.
	var panicked bool
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()

		_ = s.BulkReplaceWithOptions(BulkOptions{SortBufferBytes: 512}, func(b *BulkLoader) error {
			for i := range 50 {
				if err := b.Put(fmt.Appendf(nil, "panic-%03d", i), bytes.Repeat([]byte("p"), 100)); err != nil {
					return err
				}
			}

			panic("boom")
		})
	}()

	if !panicked {
		t.Fatal("expected panic from BulkReplace callback")
	}

	assertGetEqual(t, s, nil, []byte("keep"), []byte("original"))
	if _, err = s.Get([]byte("panic-000")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(panic-000) = %v, want ErrNotFound", err)
	}

	assertCleanSingleGenerationDir(t, dir)
}

func Test_Store_BulkReplace_ClosedStore(t *testing.T) {
	var (
		nilStore *Store
		dir      = t.TempDir()
		s        *Store
		err      error
	)

	if err = nilStore.BulkReplace(func(b *BulkLoader) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Fatalf("nil Store.BulkReplace() = %v, want ErrClosed", err)
	}

	if s, err = NewStore(dir); err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}

	if err = s.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	if err = s.BulkReplace(func(b *BulkLoader) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed BulkReplace() = %v, want ErrClosed", err)
	}

	if err = s.BulkReplaceWithOptions(BulkOptions{SortBufferBytes: 4096}, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed BulkReplaceWithOptions(nil) = %v, want ErrClosed", err)
	}
}

func Test_Store_BulkReplace_ConcurrentReaders(t *testing.T) {
	var (
		dir = t.TempDir()
		s   *Store
		err error
	)

	if s, err = NewStore(dir); err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	defer func() { _ = s.Close() }()

	const keyCount = 200
	populate := func(gen int) error {
		return s.BulkReplaceWithOptions(BulkOptions{SortBufferBytes: 2048}, func(b *BulkLoader) error {
			for i := keyCount - 1; i >= 0; i-- {
				var (
					key = fmt.Appendf(nil, "k-%04d", i)
					val = fmt.Appendf(nil, "gen-%d-val-%04d-%s", gen, i, strings.Repeat("x", (i%3)*40))
				)

				if err := b.Put(key, val); err != nil {
					return err
				}
			}

			return nil
		})
	}

	if err = populate(0); err != nil {
		t.Fatalf("initial populate(0) error = %v", err)
	}

	var (
		stop    atomic.Bool
		errCh   = make(chan error, 8)
		wg      sync.WaitGroup
		readers = 4
	)

	wg.Add(readers)
	for range readers {
		go func() {
			defer wg.Done()

			for !stop.Load() {
				var viewErr = s.View(func(tx *Tx) error {
					var (
						first []byte
						gErr  error
					)

					if first, gErr = tx.Get([]byte("k-0000")); gErr != nil {
						return gErr
					}

					// Extract generation prefix from k-0000 and verify k-0199 matches the same snapshot.
					var parts = strings.SplitN(string(first), "-val-", 2)
					if len(parts) != 2 {
						return fmt.Errorf("unexpected value format %q", first)
					}

					var last []byte
					if last, gErr = tx.Get([]byte("k-0199")); gErr != nil {
						return gErr
					}

					if !strings.HasPrefix(string(last), parts[0]+"-val-") {
						return fmt.Errorf("inconsistent snapshot: k-0000=%q, k-0199=%q", first, last)
					}

					return nil
				})
				if viewErr != nil {
					select {
					case errCh <- viewErr:
					default:
					}
					return
				}
			}
		}()
	}

	for gen := 1; gen <= 6; gen++ {
		if err = populate(gen); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("populate(%d) error = %v", gen, err)
		}
	}

	stop.Store(true)
	wg.Wait()

	select {
	case readErr := <-errCh:
		t.Fatalf("concurrent reader error: %v", readErr)
	default:
	}

	var got []byte
	if got, err = s.Get([]byte("k-0000")); err != nil || !strings.HasPrefix(string(got), "gen-6-val-") {
		t.Fatalf("final Get(k-0000) = (%q, %v), want prefix gen-6-val-", got, err)
	}
}

func Test_Store_BulkReplace_SubsequentOperations(t *testing.T) {
	var (
		dir = t.TempDir()
		s   *Store
		err error
	)

	if s, err = NewStore(dir); err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	defer func() { _ = s.Close() }()

	if err = s.BulkReplaceWithOptions(BulkOptions{SortBufferBytes: 1024}, func(b *BulkLoader) error {
		for i := range 200 {
			if err := b.Bucket("items").Put(fmt.Appendf(nil, "item-%03d", i), bytes.Repeat([]byte("v"), 80)); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("BulkReplaceWithOptions() error = %v", err)
	}

	if err = s.Put([]byte("added-root"), []byte("yes")); err != nil {
		t.Fatalf("Put() after BulkReplace error = %v", err)
	}

	if err = s.Update(func(tx *Tx) error {
		if err := tx.Bucket("items").Delete([]byte("item-005")); err != nil {
			return err
		}

		return tx.Bucket("items").Put([]byte("item-006"), []byte("updated"))
	}); err != nil {
		t.Fatalf("Update() after BulkReplace error = %v", err)
	}

	if err = s.Compact(); err != nil {
		t.Fatalf("Compact() after BulkReplace error = %v", err)
	}

	if err = s.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
		t.Fatalf("reopen error = %v", err)
	}

	assertGetEqual(t, s, nil, []byte("added-root"), []byte("yes"))
	assertGetEqual(t, s, []string{"items"}, []byte("item-006"), []byte("updated"))
	assertGetEqual(t, s, []string{"items"}, []byte("item-199"), bytes.Repeat([]byte("v"), 80))

	if _, err = s.Bucket("items").Get([]byte("item-005")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(item-005) = %v, want ErrNotFound", err)
	}
}

func Test_Store_BulkReplace_SyncModes(t *testing.T) {
	var modes = []SyncMode{SyncFull, SyncNormal, SyncNone}
	for _, mode := range modes {
		t.Run(strconv.Itoa(int(mode)), func(t *testing.T) {
			var (
				dir = t.TempDir()
				s   *Store
				err error
			)

			if s, err = NewStoreWithOptions(dir, Options{SyncMode: mode}); err != nil {
				t.Fatalf("NewStoreWithOptions() error = %v", err)
			}

			if err = s.BulkReplace(func(b *BulkLoader) error {
				if err := b.Put([]byte("k1"), []byte("v1")); err != nil {
					return err
				}

				return b.Put([]byte("k2"), bytes.Repeat([]byte("L"), 200))
			}); err != nil {
				_ = s.Close()
				t.Fatalf("BulkReplace() error = %v", err)
			}

			if err = s.Close(); err != nil {
				t.Fatalf("Close() error = %v", err)
			}

			if s, err = NewStoreWithOptions(dir, Options{SyncMode: mode, VerifyValueChecksum: true}); err != nil {
				t.Fatalf("reopen error = %v", err)
			}
			defer func() { _ = s.Close() }()

			assertGetEqual(t, s, nil, []byte("k1"), []byte("v1"))
			assertGetEqual(t, s, nil, []byte("k2"), bytes.Repeat([]byte("L"), 200))
		})
	}
}

func Benchmark_Store_BulkReplace(b *testing.B) {
	const numKeys = 50000
	var (
		rng  = rand.New(rand.NewPCG(12345, 67890))
		keys = make([][]byte, numKeys)
		vals = make([][]byte, numKeys)
	)

	for i := range numKeys {
		var k = make([]byte, 16)
		binary.BigEndian.PutUint64(k[0:8], rng.Uint64())
		binary.BigEndian.PutUint64(k[8:16], uint64(i))
		keys[i] = k

		var v = make([]byte, 32)
		binary.LittleEndian.PutUint64(v[0:8], uint64(i))
		vals[i] = v
	}

	b.Run("BulkReplace", func(b *testing.B) {
		var lastIndexBytes int64
		b.ResetTimer()
		for range b.N {
			b.StopTimer()
			var (
				dir = b.TempDir()
				s   *Store
				err error
			)

			if s, err = NewStoreWithOptions(dir, Options{SyncMode: SyncNone, DisableAutoCompact: true}); err != nil {
				b.Fatalf("NewStoreWithOptions() error = %v", err)
			}
			b.StartTimer()

			if err = s.BulkReplace(func(loader *BulkLoader) error {
				var bkt = loader.Bucket("rows")
				for i := range numKeys {
					if err := bkt.Put(keys[i], vals[i]); err != nil {
						return err
					}
				}

				return nil
			}); err != nil {
				b.Fatalf("BulkReplace() error = %v", err)
			}

			b.StopTimer()
			lastIndexBytes = s.Stats().IndexBytes
			if err = s.Close(); err != nil {
				b.Fatalf("Close() error = %v", err)
			}
		}

		b.ReportMetric(float64(lastIndexBytes), "index-bytes")
	})

	b.Run("ChunkedUpdate", func(b *testing.B) {
		const chunkSize = 1000
		var lastIndexBytes int64
		b.ResetTimer()
		for range b.N {
			b.StopTimer()
			var (
				dir = b.TempDir()
				s   *Store
				err error
			)

			if s, err = NewStoreWithOptions(dir, Options{SyncMode: SyncNone, DisableAutoCompact: true}); err != nil {
				b.Fatalf("NewStoreWithOptions() error = %v", err)
			}
			b.StartTimer()

			for start := 0; start < numKeys; start += chunkSize {
				var end = min(start+chunkSize, numKeys)
				if err = s.Update(func(tx *Tx) error {
					var bkt = tx.Bucket("rows")
					for i := start; i < end; i++ {
						if err := bkt.Put(keys[i], vals[i]); err != nil {
							return err
						}
					}

					return nil
				}); err != nil {
					b.Fatalf("Update() error = %v", err)
				}
			}

			b.StopTimer()
			lastIndexBytes = s.Stats().IndexBytes
			if err = s.Close(); err != nil {
				b.Fatalf("Close() error = %v", err)
			}
		}

		b.ReportMetric(float64(lastIndexBytes), "index-bytes")
	})
}

func assertGetEqual(t *testing.T, s *Store, bucketPath []string, key, want []byte) {
	t.Helper()

	var (
		got []byte
		err error
	)

	switch len(bucketPath) {
	case 0:
		got, err = s.Get(key)
	default:
		got, err = s.Bucket(bucketPath...).Get(key)
	}

	if err != nil {
		t.Fatalf("Get(%v, %q) error = %v", bucketPath, key, err)
	}

	if !bytes.Equal(got, want) {
		t.Fatalf("Get(%v, %q) len=%d, want len=%d", bucketPath, key, len(got), len(want))
	}
}

func assertCleanSingleGenerationDir(t *testing.T, storeDir string) {
	t.Helper()

	var (
		entries []os.DirEntry
		err     error
	)

	if entries, err = os.ReadDir(storeDir); err != nil {
		t.Fatalf("ReadDir(%q) error = %v", storeDir, err)
	}

	var genDirs []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), generationPrefix) {
			genDirs = append(genDirs, e.Name())
		}
	}

	if len(genDirs) != 1 {
		t.Fatalf("generation dirs = %v, want exactly 1", genDirs)
	}

	var genEntries []os.DirEntry
	if genEntries, err = os.ReadDir(filepath.Join(storeDir, genDirs[0])); err != nil {
		t.Fatalf("ReadDir(gen) error = %v", err)
	}

	for _, e := range genEntries {
		if e.Name() == bulkSortDirName {
			t.Fatalf("leftover %q directory inside published generation", bulkSortDirName)
		}
	}
}

type failAfterWriter struct {
	failAt int
	calls  int
	err    error
}

func (w *failAfterWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.failAt > 0 && w.calls == w.failAt {
		return 0, w.err
	}

	return len(p), nil
}

func writeTestRunFile(t *testing.T, path string, recs []bulkRecord, trailing []byte) {
	t.Helper()

	var (
		buf bytes.Buffer
		hdr [23]byte
	)

	for _, rec := range recs {
		if err := writeBulkRecord(&buf, &hdr, rec); err != nil {
			t.Fatalf("writeBulkRecord() error = %v", err)
		}
	}

	if len(trailing) > 0 {
		buf.Write(trailing)
	}

	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("WriteFile(%q) error = %v", path, err)
	}
}

func Test_BulkMergeHeap_PushPop(t *testing.T) {
	var h bulkMergeHeap
	heap.Init(&h)

	var inputs = []*bulkMergeSource{
		{cur: bulkRecord{key: []byte("b"), seq: 2}},
		{cur: bulkRecord{key: []byte("a"), seq: 3}},
		{cur: bulkRecord{key: []byte("a"), seq: 1}},
		{cur: bulkRecord{key: []byte("b"), seq: 1}},
		{cur: bulkRecord{key: []byte("c"), seq: 1}},
	}

	for _, src := range inputs {
		heap.Push(&h, src)
	}

	type wantItem struct {
		key string
		seq uint64
	}

	var want = []wantItem{
		{key: "a", seq: 1},
		{key: "a", seq: 3},
		{key: "b", seq: 1},
		{key: "b", seq: 2},
		{key: "c", seq: 1},
	}

	for i, w := range want {
		var got = heap.Pop(&h).(*bulkMergeSource)
		if string(got.cur.key) != w.key || got.cur.seq != w.seq {
			t.Fatalf("Pop()[%d] = (%q, %d), want (%q, %d)", i, got.cur.key, got.cur.seq, w.key, w.seq)
		}
	}

	if h.Len() != 0 {
		t.Fatalf("Len() = %d, want 0", h.Len())
	}
}

func Test_BulkCompareRecords(t *testing.T) {
	var (
		a1 = bulkRecord{key: []byte("a"), seq: 1}
		a2 = bulkRecord{key: []byte("a"), seq: 2}
		b1 = bulkRecord{key: []byte("b"), seq: 1}
	)

	if got := compareBulkRecords(a1, b1); got >= 0 {
		t.Fatalf("compareBulkRecords(a1, b1) = %d, want < 0", got)
	}

	if got := compareBulkRecords(b1, a1); got <= 0 {
		t.Fatalf("compareBulkRecords(b1, a1) = %d, want > 0", got)
	}

	if got := compareBulkRecords(a1, a2); got != -1 {
		t.Fatalf("compareBulkRecords(a1, a2) = %d, want -1", got)
	}

	if got := compareBulkRecords(a2, a1); got != 1 {
		t.Fatalf("compareBulkRecords(a2, a1) = %d, want 1", got)
	}

	if got := compareBulkRecords(a1, a1); got != 0 {
		t.Fatalf("compareBulkRecords(a1, a1) = %d, want 0", got)
	}
}

func Test_BulkWriteRecord_Errors(t *testing.T) {
	var (
		boom   = errors.New("write failed")
		hdr    [23]byte
		inline = bulkRecord{key: []byte("k"), value: []byte("v"), seq: 1}
		empty  = bulkRecord{key: []byte("k"), seq: 2}
		ext    = bulkRecord{key: []byte("k"), ref: valuelog.Ref{Offset: 16, Length: 128}, seq: 3}
	)

	for _, failAt := range []int{1, 2, 3} {
		var w = &failAfterWriter{failAt: failAt, err: boom}
		if err := writeBulkRecord(w, &hdr, inline); !errors.Is(err, boom) {
			t.Fatalf("writeBulkRecord(inline, failAt=%d) = %v, want %v", failAt, err, boom)
		}
	}

	if err := writeBulkRecord(&failAfterWriter{}, &hdr, inline); err != nil {
		t.Fatalf("writeBulkRecord(inline) unexpected error = %v", err)
	}

	if err := writeBulkRecord(&failAfterWriter{}, &hdr, empty); err != nil {
		t.Fatalf("writeBulkRecord(empty) unexpected error = %v", err)
	}

	for _, failAt := range []int{1, 2} {
		var w = &failAfterWriter{failAt: failAt, err: boom}
		if err := writeBulkRecord(w, &hdr, ext); !errors.Is(err, boom) {
			t.Fatalf("writeBulkRecord(ext, failAt=%d) = %v, want %v", failAt, err, boom)
		}
	}

	if err := writeBulkRecord(&failAfterWriter{}, &hdr, ext); err != nil {
		t.Fatalf("writeBulkRecord(ext) unexpected error = %v", err)
	}
}

func Test_BulkRunReader_ErrorsAndClose(t *testing.T) {
	var dir = t.TempDir()

	if _, err := newBulkRunReader(filepath.Join(dir, "missing.tmp")); err == nil {
		t.Fatal("newBulkRunReader(missing) = nil, want error")
	}

	var nilReader *bulkRunReader
	if err := nilReader.close(); err != nil {
		t.Fatalf("nil bulkRunReader.close() = %v, want nil", err)
	}

	type badCase struct {
		name string
		data []byte
	}

	makeHdr := func(keyLen uint16, flag byte) []byte {
		var b = make([]byte, 11)
		binary.LittleEndian.PutUint64(b[0:8], 1)
		binary.LittleEndian.PutUint16(b[8:10], keyLen)
		b[10] = flag
		return b
	}

	var cases = []badCase{
		{
			name: "truncated-header",
			data: []byte{1, 2, 3, 4, 5},
		},
		{
			name: "inline-missing-val-len",
			data: makeHdr(2, bulkRecordFlagInline),
		},
		{
			name: "inline-truncated-key",
			data: append(append(makeHdr(5, bulkRecordFlagInline), 0), 'a', 'b'),
		},
		{
			name: "inline-truncated-value",
			data: append(append(makeHdr(2, bulkRecordFlagInline), 5), 'a', 'b', 'v', '1'),
		},
		{
			name: "external-truncated-ref",
			data: append(makeHdr(2, bulkRecordFlagExternal), 1, 2, 3, 4),
		},
		{
			name: "external-truncated-key",
			data: append(append(makeHdr(5, bulkRecordFlagExternal), make([]byte, 12)...), 'a', 'b'),
		},
		{
			name: "invalid-flag",
			data: makeHdr(2, 99),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var p = filepath.Join(dir, tc.name+".tmp")
			if err := os.WriteFile(p, tc.data, 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}

			var r, err = newBulkRunReader(p)
			if err != nil {
				t.Fatalf("newBulkRunReader() error = %v", err)
			}
			defer func() { _ = r.close() }()

			if _, ok, nextErr := r.next(); nextErr == nil || ok {
				t.Fatalf("next() = (_, %v, %v), want (false, non-nil)", ok, nextErr)
			}
		})
	}

	// Double close returns nil; closing an already-closed underlying file returns error.
	var emptyPath = filepath.Join(dir, "empty.tmp")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatalf("WriteFile(empty) error = %v", err)
	}

	var r, err = newBulkRunReader(emptyPath)
	if err != nil {
		t.Fatalf("newBulkRunReader(empty) error = %v", err)
	}

	if _, ok, nextErr := r.next(); nextErr != nil || ok {
		t.Fatalf("next(empty) = (_, %v, %v), want (false, nil)", ok, nextErr)
	}

	if err = r.close(); err != nil {
		t.Fatalf("first close() = %v, want nil", err)
	}

	if err = r.close(); err != nil {
		t.Fatalf("second close() = %v, want nil", err)
	}

	if r, err = newBulkRunReader(emptyPath); err != nil {
		t.Fatalf("newBulkRunReader(empty 2) error = %v", err)
	}

	if err = r.file.Close(); err != nil {
		t.Fatalf("r.file.Close() error = %v", err)
	}

	if err = r.close(); err == nil {
		t.Fatal("close() on already-closed file = nil, want error")
	}
}

func Test_BulkLoader_ErrorsAndEdgeCases(t *testing.T) {
	var (
		dir = t.TempDir()
		dst *generation
		err error
	)

	if dst, err = createDetachedGeneration(dir, SyncNone); err != nil {
		t.Fatalf("createDetachedGeneration() error = %v", err)
	}
	defer func() { _ = dst.discard() }()

	var loader = newBulkLoader(dst, 1<<20, nil)

	// Empty spill and empty removeSortDir are no-ops.
	if err = loader.spill(); err != nil {
		t.Fatalf("empty spill() = %v, want nil", err)
	}

	if err = loader.removeSortDir(); err != nil {
		t.Fatalf("empty removeSortDir() = %v, want nil", err)
	}

	// putPrefixed on closed loader returns ErrClosed.
	loader.closed = true
	if err = loader.putPrefixed(rootBucketPrefix, []byte("k"), []byte("v")); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed putPrefixed() = %v, want ErrClosed", err)
	}
	loader.closed = false

	// ensureSortDir and spill fail when sortDir path is occupied by a regular file.
	var sortFile = filepath.Join(dst.dir, bulkSortDirName)
	if err = os.WriteFile(sortFile, []byte("blocker"), 0o600); err != nil {
		t.Fatalf("WriteFile(sortFile) error = %v", err)
	}

	if err = loader.Put([]byte("k1"), []byte("v1")); err != nil {
		t.Fatalf("Put(k1) error = %v", err)
	}

	if err = loader.spill(); err == nil {
		t.Fatal("spill() with blocked sortDir = nil, want error")
	}

	if err = os.Remove(sortFile); err != nil {
		t.Fatalf("Remove(sortFile) error = %v", err)
	}

	// Put duplicate keys (including external values) into the same spill buffer so spill deduplicates them.
	var extVal = bytes.Repeat([]byte("E"), 128)
	if err = loader.Put([]byte("dup"), extVal); err != nil {
		t.Fatalf("Put(dup 1) error = %v", err)
	}

	if err = loader.Put([]byte("dup"), []byte("latest")); err != nil {
		t.Fatalf("Put(dup 2) error = %v", err)
	}

	if err = loader.spill(); err != nil {
		t.Fatalf("spill() error = %v", err)
	}

	var wantDead = uint64(valuelog.HeaderSize + len(rootBucketPrefix) + len("dup") + len(extVal))
	if loader.deadValueBytes != wantDead {
		t.Fatalf("deadValueBytes = %d, want %d", loader.deadValueBytes, wantDead)
	}

	// Pre-create next run file to trigger O_EXCL failure in spill().
	var collidingPath = filepath.Join(loader.sortDir, fmt.Sprintf("run-%06d.tmp", loader.nextRunID+1))
	if err = os.WriteFile(collidingPath, nil, 0o600); err != nil {
		t.Fatalf("WriteFile(collidingPath) error = %v", err)
	}

	if err = loader.Put([]byte("k2"), []byte("v2")); err != nil {
		t.Fatalf("Put(k2) error = %v", err)
	}

	if err = loader.spill(); err == nil {
		t.Fatal("spill() with colliding run file = nil, want error")
	}

	// Populated removeSortDir removes the directory and clears state.
	if err = loader.removeSortDir(); err != nil {
		t.Fatalf("removeSortDir() error = %v", err)
	}

	if loader.sortDir != "" || loader.runPaths != nil {
		t.Fatalf("after removeSortDir(): sortDir=%q runPaths=%v, want empty", loader.sortDir, loader.runPaths)
	}

	// putPrefixed fails when value log is closed and value is external.
	if err = dst.values.Close(); err != nil {
		t.Fatalf("dst.values.Close() error = %v", err)
	}

	if err = loader.Put([]byte("ext-fail"), make([]byte, 4<<20)); err == nil {
		t.Fatal("Put(external) with closed value log = nil, want error")
	}
}

func Test_BulkLoader_FinishAndBuildErrors(t *testing.T) {
	t.Run("buildDirect-closing", func(t *testing.T) {
		var (
			dir     = t.TempDir()
			dst, _  = createDetachedGeneration(dir, SyncNone)
			closing atomic.Bool
		)
		defer func() { _ = dst.discard() }()

		var loader = newBulkLoader(dst, 1<<20, &closing)
		for i := range 256 {
			if err := loader.Put(fmt.Appendf(nil, "k-%04d", i), []byte("v")); err != nil {
				t.Fatalf("Put() error = %v", err)
			}
		}

		closing.Store(true)
		if _, err := loader.finish(); !errors.Is(err, ErrClosed) {
			t.Fatalf("finish() with closing=true during buildDirect = %v, want ErrClosed", err)
		}
	})

	t.Run("buildDirect-builder-add-error", func(t *testing.T) {
		var (
			dir    = t.TempDir()
			dst, _ = createDetachedGeneration(dir, SyncNone)
			boom   = errors.New("write pages failed")
		)
		defer func() { _ = dst.discard() }()

		var loader = newBulkLoader(dst, 1<<30, nil)
		var val = bytes.Repeat([]byte("v"), 64)
		for i := range 6000 {
			if err := loader.Put(fmt.Appendf(nil, "k-%06d-%s", i, bytes.Repeat([]byte("a"), 120)), val); err != nil {
				t.Fatalf("Put() error = %v", err)
			}
		}

		var builder = tree.MakeBuilder(func(_ uint64, _ []byte) error {
			return boom
		})

		if err := loader.buildDirect(&builder); !errors.Is(err, boom) {
			t.Fatalf("buildDirect() = %v, want %v", err, boom)
		}
	})

	t.Run("finish-closing-after-build", func(t *testing.T) {
		var (
			dir     = t.TempDir()
			dst, _  = createDetachedGeneration(dir, SyncNone)
			closing atomic.Bool
		)
		defer func() { _ = dst.discard() }()

		var loader = newBulkLoader(dst, 1<<20, &closing)
		if err := loader.Put([]byte("k1"), []byte("v1")); err != nil {
			t.Fatalf("Put() error = %v", err)
		}

		closing.Store(true)
		if _, err := loader.finish(); !errors.Is(err, ErrClosed) {
			t.Fatalf("finish() with closing=true after build = %v, want ErrClosed", err)
		}
	})

	t.Run("finish-builder-finish-error", func(t *testing.T) {
		var (
			dir    = t.TempDir()
			dst, _ = createDetachedGeneration(dir, SyncNone)
		)
		defer func() { _ = dst.discard() }()

		var loader = newBulkLoader(dst, 1<<20, nil)
		if err := loader.Put([]byte("k1"), []byte("v1")); err != nil {
			t.Fatalf("Put() error = %v", err)
		}

		_ = dst.index.Close()
		if _, err := loader.finish(); err == nil {
			t.Fatal("finish() with closed index and 1 key = nil, want error")
		}
	})

	t.Run("finish-valbatch-flush-error", func(t *testing.T) {
		var (
			dir    = t.TempDir()
			dst, _ = createDetachedGeneration(dir, SyncNone)
		)
		defer func() { _ = dst.discard() }()

		var loader = newBulkLoader(dst, 1<<20, nil)
		if err := loader.Put([]byte("k1"), bytes.Repeat([]byte("V"), 200)); err != nil {
			t.Fatalf("Put() error = %v", err)
		}

		_ = dst.values.Close()
		if _, err := loader.finish(); err == nil {
			t.Fatal("finish() with closed values after external Put = nil, want error")
		}
	})

	t.Run("finish-values-sync-error", func(t *testing.T) {
		var (
			dir    = t.TempDir()
			dst, _ = createDetachedGeneration(dir, SyncFull)
		)
		defer func() { _ = dst.discard() }()

		var loader = newBulkLoader(dst, 1<<20, nil)
		if err := loader.Put([]byte("k1"), []byte("inline")); err != nil {
			t.Fatalf("Put() error = %v", err)
		}

		_ = dst.values.Close()
		if _, err := loader.finish(); err == nil {
			t.Fatal("finish() with closed values (SyncFull) = nil, want error")
		}
	})

	t.Run("finish-commit-built-error", func(t *testing.T) {
		var (
			dir    = t.TempDir()
			dst, _ = createDetachedGeneration(dir, SyncNone)
		)
		defer func() { _ = dst.discard() }()

		var loader = newBulkLoader(dst, 1<<20, nil)
		_ = dst.index.Close()
		if _, err := loader.finish(); err == nil {
			t.Fatal("finish() with closed index and 0 keys = nil, want error")
		}
	})
}

func Test_BulkLoader_MergeErrors(t *testing.T) {
	var (
		dir  = t.TempDir()
		boom = errors.New("emit failed")
	)

	t.Run("mergeSources-edge-and-errors", func(t *testing.T) {
		var loader BulkLoader

		// Empty sources returns nil.
		if err := loader.mergeSources(nil, func(bulkRecord) error { return boom }); err != nil {
			t.Fatalf("mergeSources(nil) = %v, want nil", err)
		}

		if err := loader.mergeSources([]*bulkMergeSource{{}}, func(bulkRecord) error { return boom }); err != nil {
			t.Fatalf("mergeSources(empty mem) = %v, want nil", err)
		}

		// Corrupt first record causes initial advance error.
		var badFirst = filepath.Join(dir, "bad-first.tmp")
		if err := os.WriteFile(badFirst, []byte{1, 2, 3}, 0o600); err != nil {
			t.Fatalf("WriteFile(badFirst) error = %v", err)
		}

		var r1, err = newBulkRunReader(badFirst)
		if err != nil {
			t.Fatalf("newBulkRunReader(badFirst) error = %v", err)
		}
		defer func() { _ = r1.close() }()

		if err = loader.mergeSources([]*bulkMergeSource{{reader: r1}}, func(bulkRecord) error { return nil }); err == nil {
			t.Fatal("mergeSources(badFirst) = nil, want error")
		}

		// Valid first record + truncated second record causes loop advance error.
		var badSecond = filepath.Join(dir, "bad-second.tmp")
		writeTestRunFile(t, badSecond, []bulkRecord{{key: []byte("a"), value: []byte("1"), seq: 1}}, []byte{1, 2, 3})

		var r2 *bulkRunReader
		if r2, err = newBulkRunReader(badSecond); err != nil {
			t.Fatalf("newBulkRunReader(badSecond) error = %v", err)
		}
		defer func() { _ = r2.close() }()

		if err = loader.mergeSources([]*bulkMergeSource{{reader: r2}}, func(bulkRecord) error { return nil }); err == nil {
			t.Fatal("mergeSources(badSecond) = nil, want error")
		}

		// emit fails on intermediate record (2 distinct keys).
		var twoRecs = &bulkMergeSource{mem: []bulkRecord{
			{key: []byte("a"), value: []byte("1"), seq: 1},
			{key: []byte("b"), value: []byte("2"), seq: 2},
		}}
		if err = loader.mergeSources([]*bulkMergeSource{twoRecs}, func(bulkRecord) error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("mergeSources(emit intermediate err) = %v, want %v", err, boom)
		}

		// emit fails on final pending record (1 key).
		var oneRec = &bulkMergeSource{mem: []bulkRecord{
			{key: []byte("a"), value: []byte("1"), seq: 1},
		}}
		if err = loader.mergeSources([]*bulkMergeSource{oneRec}, func(bulkRecord) error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("mergeSources(emit final err) = %v, want %v", err, boom)
		}
	})

	t.Run("mergeRunsToFile-and-buildMerged-errors", func(t *testing.T) {
		var (
			genDir  = t.TempDir()
			dst, _  = createDetachedGeneration(genDir, SyncNone)
			closing atomic.Bool
		)
		defer func() { _ = dst.discard() }()

		var loader = newBulkLoader(dst, 1<<20, &closing)
		if err := loader.ensureSortDir(); err != nil {
			t.Fatalf("ensureSortDir() error = %v", err)
		}

		var validRun = filepath.Join(loader.sortDir, "valid.tmp")
		var recs = make([]bulkRecord, 260)
		for i := range recs {
			recs[i] = bulkRecord{
				key:   fmt.Appendf(nil, "k-%04d", i),
				value: []byte("v"),
				seq:   uint64(i + 1),
			}
		}
		writeTestRunFile(t, validRun, recs, nil)

		var missingRun = filepath.Join(loader.sortDir, "missing.tmp")

		// Missing second run closes first reader via defer and returns error.
		if _, err := loader.mergeRunsToFile([]string{validRun, missingRun}); err == nil {
			t.Fatal("mergeRunsToFile(missing 2nd) = nil, want error")
		}

		// Pre-create next output path to trigger O_EXCL failure.
		var collidingOut = filepath.Join(loader.sortDir, fmt.Sprintf("run-%06d.tmp", loader.nextRunID+1))
		if err := os.WriteFile(collidingOut, nil, 0o600); err != nil {
			t.Fatalf("WriteFile(collidingOut) error = %v", err)
		}

		if _, err := loader.mergeRunsToFile([]string{validRun}); err == nil {
			t.Fatal("mergeRunsToFile(colliding out) = nil, want error")
		}

		// Closing flag stops mergeRunsToFile with ErrClosed and cleans up output file.
		closing.Store(true)
		if _, err := loader.mergeRunsToFile([]string{validRun}); !errors.Is(err, ErrClosed) {
			t.Fatalf("mergeRunsToFile(closing) = %v, want ErrClosed", err)
		}
		closing.Store(false)

		// Corrupt run returns wrapped error from mergeRunsToFile.
		var corruptRun = filepath.Join(loader.sortDir, "corrupt.tmp")
		writeTestRunFile(t, corruptRun, recs[:1], []byte{1, 2, 3})
		if _, err := loader.mergeRunsToFile([]string{corruptRun}); err == nil {
			t.Fatal("mergeRunsToFile(corrupt) = nil, want error")
		}

		// buildMerged with > bulkMergeFanIn runs propagates mergeRunsToFile error.
		var manyPaths = make([]string, bulkMergeFanIn+1)
		for i := range manyPaths {
			manyPaths[i] = validRun
		}
		manyPaths[0] = missingRun
		loader.runPaths = manyPaths
		if _, err := loader.finish(); err == nil {
			t.Fatal("finish() with >64 runs containing missing run = nil, want error")
		}

		// buildMerged with <= bulkMergeFanIn runs propagates newBulkRunReader error.
		loader.runPaths = []string{missingRun}
		if _, err := loader.finish(); err == nil {
			t.Fatal("finish() with missing run = nil, want error")
		}

		// buildMerged with closing=true returns ErrClosed.
		loader.runPaths = []string{validRun}
		closing.Store(true)
		if _, err := loader.finish(); !errors.Is(err, ErrClosed) {
			t.Fatalf("finish() buildMerged with closing=true = %v, want ErrClosed", err)
		}
	})
}

func Test_Store_BulkReplace_ErrorPaths(t *testing.T) {
	t.Run("nil-live-snapshot", func(t *testing.T) {
		var (
			dir = t.TempDir()
			s   *Store
			err error
		)

		if s, err = NewStore(dir); err != nil {
			t.Fatalf("NewStore() error = %v", err)
		}
		var saved = s.live.Swap(nil)
		defer func() {
			s.live.Store(saved)
			_ = s.Close()
		}()

		if err = s.BulkReplace(func(b *BulkLoader) error { return nil }); !errors.Is(err, ErrClosed) {
			t.Fatalf("BulkReplace(live=nil) = %v, want ErrClosed", err)
		}
	})

	t.Run("blocked-writes", func(t *testing.T) {
		var (
			dir  = t.TempDir()
			boom = errors.New("writes blocked")
			s    *Store
			err  error
		)

		if s, err = NewStore(dir); err != nil {
			t.Fatalf("NewStore() error = %v", err)
		}
		defer func() { _ = s.Close() }()

		s.live.Load().generation.index.BlockWrites(boom)
		if err = s.BulkReplace(func(b *BulkLoader) error { return nil }); !errors.Is(err, boom) {
			t.Fatalf("BulkReplace(blocked) = %v, want %v", err, boom)
		}

		// Also exercise finishBulkReplace s.writable() error path directly.
		var dst, dstErr = createDetachedGeneration(dir, SyncNone)
		if dstErr != nil {
			t.Fatalf("createDetachedGeneration() error = %v", dstErr)
		}
		defer func() { _ = dst.discard() }()

		if _, _, _, err = s.finishBulkReplace(dst, 0, ""); !errors.Is(err, boom) {
			t.Fatalf("finishBulkReplace(blocked) = %v, want %v", err, boom)
		}
	})

	t.Run("finish-closing-during-callback", func(t *testing.T) {
		var (
			dir = t.TempDir()
			s   *Store
			err error
		)

		if s, err = NewStore(dir); err != nil {
			t.Fatalf("NewStore() error = %v", err)
		}
		defer func() {
			s.closing.Store(false)
			_ = s.Close()
		}()

		err = s.BulkReplace(func(b *BulkLoader) error {
			if err := b.Put([]byte("k1"), []byte("v1")); err != nil {
				return err
			}
			s.closing.Store(true)
			return nil
		})
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("BulkReplace(closing in fn) = %v, want ErrClosed", err)
		}

		// Also exercise finishBulkReplace s.closing.Load() check directly.
		var dst, dstErr = createDetachedGeneration(dir, SyncNone)
		if dstErr != nil {
			t.Fatalf("createDetachedGeneration() error = %v", dstErr)
		}
		defer func() { _ = dst.discard() }()

		if _, _, _, err = s.finishBulkReplace(dst, 0, ""); !errors.Is(err, ErrClosed) {
			t.Fatalf("finishBulkReplace(closing) = %v, want ErrClosed", err)
		}
	})

	t.Run("publish-manifest-failed-not-renamed", func(t *testing.T) {
		var (
			dir  = t.TempDir()
			boom = errors.New("rename failed")
			s    *Store
			err  error
		)

		if s, err = NewStore(dir); err != nil {
			t.Fatalf("NewStore() error = %v", err)
		}
		defer func() { _ = s.Close() }()

		if err = s.Put([]byte("keep"), []byte("v1")); err != nil {
			t.Fatalf("Put(keep) error = %v", err)
		}

		s.publishManifestHook = func(dst *generation, manifest string) (bool, error) {
			return false, boom
		}
		defer func() { s.publishManifestHook = nil }()

		err = s.BulkReplace(func(b *BulkLoader) error {
			return b.Put([]byte("new"), []byte("v2"))
		})
		if !errors.Is(err, boom) {
			t.Fatalf("BulkReplace(publish not renamed) = %v, want %v", err, boom)
		}

		assertGetEqual(t, s, nil, []byte("keep"), []byte("v1"))
		assertCleanSingleGenerationDir(t, dir)
	})

	t.Run("publish-manifest-renamed-with-sync-error", func(t *testing.T) {
		var (
			dir  = t.TempDir()
			boom = errors.New("dir sync failed")
			s    *Store
			err  error
		)

		if s, err = NewStore(dir); err != nil {
			t.Fatalf("NewStore() error = %v", err)
		}
		defer func() { _ = s.Close() }()

		if err = s.Put([]byte("old"), []byte("v1")); err != nil {
			t.Fatalf("Put(old) error = %v", err)
		}

		s.publishManifestHook = func(dst *generation, manifest string) (bool, error) {
			var renamed, pubErr = dst.publishManifest(manifest)
			if pubErr != nil {
				return renamed, pubErr
			}
			return true, boom
		}
		defer func() { s.publishManifestHook = nil }()

		err = s.BulkReplace(func(b *BulkLoader) error {
			return b.Put([]byte("new"), []byte("v2"))
		})
		if !errors.Is(err, boom) {
			t.Fatalf("BulkReplace(publish sync err) = %v, want %v", err, boom)
		}

		// Subsequent writes must be blocked until reopen.
		if putErr := s.Put([]byte("after"), []byte("v3")); !errors.Is(putErr, boom) {
			t.Fatalf("Put() after partial publish = %v, want %v", putErr, boom)
		}

		// New data is live and both generations are retained on disk.
		assertGetEqual(t, s, nil, []byte("new"), []byte("v2"))
	})
}

var _ io.Writer = (*failAfterWriter)(nil)
