package kura

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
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
