package kura

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

func Test_Bucket_CRUD(t *testing.T) {
	type testcase struct {
		name    string
		path    []string
		nested  []string
		key     []byte
		value   []byte
		updated []byte
	}

	var tests = []testcase{
		{
			name:    "top-level inline",
			path:    []string{"users"},
			key:     []byte("alice"),
			value:   []byte("v1"),
			updated: []byte("v2"),
		},
		{
			name:    "top-level external",
			path:    []string{"blobs"},
			key:     []byte("doc-1"),
			value:   bytes.Repeat([]byte("a"), valuelog.InlineLimit+128),
			updated: bytes.Repeat([]byte("b"), valuelog.InlineLimit+256),
		},
		{
			name:    "multi-segment path",
			path:    []string{"tenant", "acme", "users"},
			key:     []byte("bob"),
			value:   []byte("admin"),
			updated: []byte("owner"),
		},
		{
			name:    "nested via chaining",
			path:    []string{"tenant"},
			nested:  []string{"acme", "roles"},
			key:     []byte("r1"),
			value:   []byte("read"),
			updated: []byte("write"),
		},
		{
			name:    "empty key and empty value",
			path:    []string{"meta"},
			key:     []byte{},
			value:   []byte{},
			updated: []byte("non-empty"),
		},
		{
			name:    "empty segment list",
			path:    nil,
			key:     []byte("root-key"),
			value:   []byte("root-val"),
			updated: []byte("root-val-2"),
		},
		{
			name:    "single empty string segment",
			path:    []string{""},
			key:     []byte("k"),
			value:   []byte("v"),
			updated: []byte("v2"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var s = openTestStore(t, t.TempDir())
			var b = s.Bucket(tt.path...)
			if len(tt.nested) > 0 {
				b = b.Bucket(tt.nested...)
			}

			if _, err := b.Get(tt.key); !errors.Is(err, ErrNotFound) {
				t.Fatalf("initial Get = %v, want ErrNotFound", err)
			}
			if err := b.View(tt.key, func([]byte) error { return nil }); !errors.Is(err, ErrNotFound) {
				t.Fatalf("initial View = %v, want ErrNotFound", err)
			}
			if err := b.Read(tt.key, func(io.ReadSeeker) error { return nil }); !errors.Is(err, ErrNotFound) {
				t.Fatalf("initial Read = %v, want ErrNotFound", err)
			}

			if err := b.Put(tt.key, tt.value); err != nil {
				t.Fatalf("Put: %v", err)
			}
			assertBucketValue(t, b, tt.key, tt.value)

			if err := b.Put(tt.key, tt.updated); err != nil {
				t.Fatalf("Put update: %v", err)
			}
			assertBucketValue(t, b, tt.key, tt.updated)

			if err := b.Delete(tt.key); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			if _, err := b.Get(tt.key); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Get after Delete = %v, want ErrNotFound", err)
			}
			// Deleting an absent key succeeds.
			if err := b.Delete(tt.key); err != nil {
				t.Fatalf("Delete absent: %v", err)
			}
		})
	}
}

func Test_Bucket_NilAndClosedGuards(t *testing.T) {
	var (
		nilBucket *Bucket
		nilStore  *Store
		fromNil   = nilStore.Bucket("a").Bucket("b")
		s         = openTestStore(t, t.TempDir())
		closedB   = s.Bucket("closed")
	)

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	var cases = []struct {
		name string
		b    *Bucket
	}{
		{name: "nil receiver", b: nilBucket},
		{name: "chained from nil receiver", b: nilBucket.Bucket("x")},
		{name: "nil store", b: fromNil},
		{name: "closed store", b: closedB},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.b.Put([]byte("k"), []byte("v")); !errors.Is(err, ErrClosed) {
				t.Fatalf("Put = %v, want ErrClosed", err)
			}
			if _, err := tc.b.Get([]byte("k")); !errors.Is(err, ErrClosed) {
				t.Fatalf("Get = %v, want ErrClosed", err)
			}
			if err := tc.b.Delete([]byte("k")); !errors.Is(err, ErrClosed) {
				t.Fatalf("Delete = %v, want ErrClosed", err)
			}
			if err := tc.b.View([]byte("k"), func([]byte) error { return nil }); !errors.Is(err, ErrClosed) {
				t.Fatalf("View = %v, want ErrClosed", err)
			}
			if err := tc.b.Read([]byte("k"), func(io.ReadSeeker) error { return nil }); !errors.Is(err, ErrClosed) {
				t.Fatalf("Read = %v, want ErrClosed", err)
			}
			if _, err := tc.b.Scan(nil, nil); !errors.Is(err, ErrClosed) {
				t.Fatalf("Scan = %v, want ErrClosed", err)
			}
			if _, err := tc.b.ScanPrefix(nil); !errors.Is(err, ErrClosed) {
				t.Fatalf("ScanPrefix = %v, want ErrClosed", err)
			}
		})
	}

	t.Run("oversized key returns ErrKeyTooLarge", func(t *testing.T) {
		var openStore = openTestStore(t, t.TempDir())
		var b = openStore.Bucket("users")
		var tooBig = bytes.Repeat([]byte{'x'}, tree.MaxKeySize)
		if err := b.Put(tooBig, []byte("v")); !errors.Is(err, ErrKeyTooLarge) {
			t.Fatalf("Put oversized = %v, want ErrKeyTooLarge", err)
		}
		if err := b.Delete(tooBig); !errors.Is(err, ErrKeyTooLarge) {
			t.Fatalf("Delete oversized = %v, want ErrKeyTooLarge", err)
		}
	})
}

func Test_Bucket_CollisionSafety(t *testing.T) {
	var s = openTestStore(t, t.TempDir())

	// Bucket("a", "b") == Bucket("a").Bucket("b") != Bucket("a/b").
	var (
		abMulti   = s.Bucket("a", "b")
		abChained = s.Bucket("a").Bucket("b")
		abSlash   = s.Bucket("a/b")
	)

	if !bytes.Equal(abMulti.prefix, abChained.prefix) {
		t.Fatalf("prefix mismatch: multi=%x chained=%x", abMulti.prefix, abChained.prefix)
	}
	if bytes.Equal(abMulti.prefix, abSlash.prefix) {
		t.Fatalf("prefix collision between Bucket(a, b) and Bucket(a/b): %x", abMulti.prefix)
	}

	// Bucket().Bucket("a") == Bucket("a") == Bucket("a").Bucket().
	if !bytes.Equal(s.Bucket().Bucket("a").prefix, s.Bucket("a").prefix) {
		t.Fatalf("Bucket().Bucket(a) != Bucket(a)")
	}
	if !bytes.Equal(s.Bucket("a").Bucket().prefix, s.Bucket("a").prefix) {
		t.Fatalf("Bucket(a).Bucket() != Bucket(a)")
	}

	type entry struct {
		name string
		b    *Bucket
		key  []byte
		val  []byte
	}

	var longSeg = strings.Repeat("x", 150) // >= 128 bytes: multi-byte uvarint
	var entries = []entry{
		{name: "a,b key k", b: abMulti, key: []byte("k"), val: []byte("from-a-b")},
		{name: "a/b key k", b: abSlash, key: []byte("k"), val: []byte("from-a-slash-b")},
		{name: "ab key c", b: s.Bucket("ab"), key: []byte("c"), val: []byte("from-ab-c")},
		{name: "a key bc", b: s.Bucket("a"), key: []byte("bc"), val: []byte("from-a-bc")},
		{name: "nul in bucket name", b: s.Bucket("a\x00b"), key: []byte("k"), val: []byte("from-nul-bucket")},
		{name: "a with nul-prefixed key", b: s.Bucket("a"), key: []byte("\x00bk"), val: []byte("from-nul-key")},
		{name: "a-nul bucket", b: s.Bucket("a\x00"), key: []byte("k"), val: []byte("from-a-nul")},
		{name: "a bucket empty key", b: s.Bucket("a"), key: []byte{}, val: []byte("from-a-empty")},
		{name: "empty path empty key", b: s.Bucket(), key: []byte{}, val: []byte("from-root-empty")},
		{name: "empty segment empty key", b: s.Bucket(""), key: []byte{}, val: []byte("from-empty-seg")},
		{name: "double empty segment", b: s.Bucket("", ""), key: []byte{}, val: []byte("from-two-empty-segs")},
		{name: "long segment", b: s.Bucket(longSeg), key: []byte("k"), val: []byte("from-long-seg")},
		{name: "long segment plus 1", b: s.Bucket(longSeg + "y"), key: []byte("k"), val: []byte("from-long-seg-y")},
	}

	for _, e := range entries {
		if err := e.b.Put(e.key, e.val); err != nil {
			t.Fatalf("%s Put: %v", e.name, err)
		}
	}

	// Verify chained bucket reads the same entry written via multi-segment bucket.
	assertBucketValue(t, abChained, []byte("k"), []byte("from-a-b"))

	// Verify every distinct (bucket, key) pair preserved its own value.
	for _, e := range entries {
		t.Run(e.name, func(t *testing.T) {
			assertBucketValue(t, e.b, e.key, e.val)
		})
	}
}

func Test_Bucket_SubBucketIsolation(t *testing.T) {
	var (
		s      = openTestStore(t, t.TempDir())
		root   = s.Bucket()
		parent = s.Bucket("parent")
		child  = parent.Bucket("child")
		grand  = child.Bucket("grand")
		sib    = s.Bucket("parent2")
	)

	var seed = []struct {
		b    *Bucket
		keys []string
	}{
		{b: root, keys: []string{"r1", "r2"}},
		{b: parent, keys: []string{"", "a", "b", "ff\xff", "\xff\xff"}},
		{b: child, keys: []string{"c1", "c2", "a"}},
		{b: grand, keys: []string{"g1"}},
		{b: sib, keys: []string{"s1"}},
	}

	for _, group := range seed {
		for _, k := range group.keys {
			if err := group.b.Put([]byte(k), []byte("v:"+k)); err != nil {
				t.Fatal(err)
			}
		}
	}

	var scanTests = []struct {
		name  string
		b     *Bucket
		start []byte
		end   []byte
		want  []string
	}{
		{name: "root bucket excludes named buckets", b: root, want: []string{"r1", "r2"}},
		{name: "parent scan excludes child and grand", b: parent, want: []string{"", "a", "b", "ff\xff", "\xff\xff"}},
		{name: "child scan excludes parent and grand", b: child, want: []string{"a", "c1", "c2"}},
		{name: "grand scan only sees grand", b: grand, want: []string{"g1"}},
		{name: "sibling scan only sees sibling", b: sib, want: []string{"s1"}},
		{name: "parent bounded scan", b: parent, start: []byte("a"), end: []byte("c"), want: []string{"a", "b"}},
		{name: "parent empty upper bound", b: parent, end: []byte{}, want: nil},
		{name: "parent reversed bounds", b: parent, start: []byte("z"), end: []byte("a"), want: nil},
	}

	for _, tt := range scanTests {
		t.Run("Scan/"+tt.name, func(t *testing.T) {
			var it, err = tt.b.Scan(tt.start, tt.end)
			if err != nil {
				t.Fatal(err)
			}

			var got = collectIteratorKeys(t, it)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}

	var prefixTests = []struct {
		name   string
		b      *Bucket
		prefix []byte
		want   []string
	}{
		{name: "parent nil prefix", b: parent, prefix: nil, want: []string{"", "a", "b", "ff\xff", "\xff\xff"}},
		{name: "parent 0xff prefix", b: parent, prefix: []byte{0xff, 0xff}, want: []string{"\xff\xff"}},
		{name: "child c prefix", b: child, prefix: []byte("c"), want: []string{"c1", "c2"}},
		{name: "parent c prefix empty", b: parent, prefix: []byte("c"), want: nil},
	}

	for _, tt := range prefixTests {
		t.Run("ScanPrefix/"+tt.name, func(t *testing.T) {
			var it, err = tt.b.ScanPrefix(tt.prefix)
			if err != nil {
				t.Fatal(err)
			}

			var got = collectIteratorKeys(t, it)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func Test_Bucket_ScanOrderAndSeek(t *testing.T) {
	var (
		s = openTestStore(t, t.TempDir())
		b = s.Bucket("orders", "2026")
	)

	// Populate sibling and child buckets to verify Seek never crosses boundaries.
	if err := s.Bucket("orders").Put([]byte("0000"), []byte("parent")); err != nil {
		t.Fatal(err)
	}
	if err := b.Bucket("sub").Put([]byte("0000"), []byte("child")); err != nil {
		t.Fatal(err)
	}

	const count = 40
	var keys = make([][]byte, count)
	var vals = make([][]byte, count)
	for i := range count {
		keys[i] = []byte(fmt.Sprintf("k/%04d", i*2))
		switch i % 2 {
		case 0:
			vals[i] = []byte(fmt.Sprintf("inline-%04d", i))
		default:
			vals[i] = bytes.Repeat([]byte{byte(i)}, valuelog.InlineLimit+64)
		}
		if err := b.Put(keys[i], vals[i]); err != nil {
			t.Fatal(err)
		}
	}

	var it, err = b.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = it.Close() })

	// Verify natural byte order and owned copies vs views.
	for i := range count {
		if !it.Next() {
			t.Fatalf("missing entry %d: %v", i, it.Err())
		}
		if !bytes.Equal(it.KeyView(), keys[i]) || !bytes.Equal(it.ValueView(), vals[i]) {
			t.Fatalf("entry %d view mismatch: key=%q", i, it.KeyView())
		}

		var kCopy, vCopy = it.Key(), it.Value()
		if !bytes.Equal(kCopy, keys[i]) || !bytes.Equal(vCopy, vals[i]) {
			t.Fatalf("entry %d copy mismatch: key=%q", i, kCopy)
		}

		// Mutating copies must not corrupt views.
		clear(kCopy)
		clear(vCopy)
		if !bytes.Equal(it.KeyView(), keys[i]) || !bytes.Equal(it.ValueView(), vals[i]) {
			t.Fatalf("entry %d view mutated via copy", i)
		}
	}
	if it.Next() || it.Err() != nil {
		t.Fatalf("expected exhaustion, err=%v", it.Err())
	}

	// Verify Seek forward, backward, between keys, and past bucket end.
	var seekIt *Iterator
	if seekIt, err = b.Scan(nil, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = seekIt.Close() })

	var checks = []struct {
		target []byte
		want   int
	}{
		{target: keys[25], want: 25},
		{target: keys[3], want: 3},
		{target: []byte("k/0011"), want: 6}, // between k/0010 (idx 5) and k/0012 (idx 6)
		{target: keys[39], want: 39},
		{target: []byte{}, want: 0},
	}

	for _, c := range checks {
		if !seekIt.Seek(c.target) {
			t.Fatalf("Seek(%q) = false, err=%v", c.target, seekIt.Err())
		}
		if !bytes.Equal(seekIt.KeyView(), keys[c.want]) || !bytes.Equal(seekIt.ValueView(), vals[c.want]) {
			t.Fatalf("Seek(%q) landed on %q, want %q", c.target, seekIt.KeyView(), keys[c.want])
		}
	}

	if seekIt.Seek([]byte("z")) {
		t.Fatalf("Seek past bucket end returned true: %q", seekIt.KeyView())
	}
	if seekIt.Next() || seekIt.Err() != nil {
		t.Fatalf("Next after Seek past bucket end: ok or err=%v", seekIt.Err())
	}
}

func Test_Batch_Bucket(t *testing.T) {
	var (
		s       = openTestStore(t, t.TempDir())
		users   = s.Bucket("users")
		nested  = s.Bucket("a", "b")
		chained = s.Bucket("a").Bucket("b")
	)

	// Seed a key to delete atomically.
	if err := users.Put([]byte("old"), []byte("remove-me")); err != nil {
		t.Fatal(err)
	}

	var batch = NewBatch()
	batch.Bucket("users").Put([]byte("alice"), []byte("1"))
	batch.Bucket("users").Delete([]byte("old"))
	batch.Bucket("a").Bucket("b").Put([]byte("k1"), []byte("v1"))
	batch.Bucket("a", "b").Put([]byte("k2"), []byte("v2"))

	if err := s.Apply(batch); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	assertBucketValue(t, users, []byte("alice"), []byte("1"))
	if _, err := users.Get([]byte("old")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get deleted key = %v, want ErrNotFound", err)
	}
	assertBucketValue(t, nested, []byte("k1"), []byte("v1"))
	assertBucketValue(t, chained, []byte("k2"), []byte("v2"))

	// Validation failure in one bucket must not partially commit another bucket.
	batch.Reset()
	batch.Bucket("users").Put([]byte("bob"), []byte("2"))
	batch.Bucket("a", "b").Put(bytes.Repeat([]byte{'x'}, tree.MaxKeySize), []byte("too-big"))
	if err := s.Apply(batch); !errors.Is(err, ErrKeyTooLarge) {
		t.Fatalf("Apply oversized = %v, want ErrKeyTooLarge", err)
	}
	if _, err := users.Get([]byte("bob")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("partial commit occurred for bob: %v", err)
	}

	// Nil Batch and nil BatchBucket guards must not panic.
	var (
		nilBatch  *Batch
		nilBB     *BatchBucket
		fromNilBB = nilBatch.Bucket("x").Bucket("y")
	)

	nilBB.Put([]byte("k"), []byte("v"))
	nilBB.Delete([]byte("k"))
	nilBB.Bucket("z").Put([]byte("k"), []byte("v"))
	fromNilBB.Put([]byte("k"), []byte("v"))
	fromNilBB.Delete([]byte("k"))
}

func Test_Bucket_LargeKeys(t *testing.T) {
	var (
		s = openTestStore(t, t.TempDir())
		b = s.Bucket("large", "keys")
	)

	var (
		k1 = bytes.Repeat([]byte{'a'}, 300)
		k2 = bytes.Repeat([]byte{'b'}, 600)
		k3 = bytes.Repeat([]byte{'c'}, 1000)
		v1 = []byte("val-1")
		v2 = bytes.Repeat([]byte{'2'}, valuelog.InlineLimit+100)
		v3 = []byte("val-3")
	)

	if err := b.Put(k1, v1); err != nil {
		t.Fatalf("Put k1: %v", err)
	}
	if err := b.Put(k2, v2); err != nil {
		t.Fatalf("Put k2: %v", err)
	}

	var batch = NewBatch()
	batch.Bucket("large", "keys").Put(k3, v3)
	if err := s.Apply(batch); err != nil {
		t.Fatalf("Apply k3: %v", err)
	}

	assertBucketValue(t, b, k1, v1)
	assertBucketValue(t, b, k2, v2)
	assertBucketValue(t, b, k3, v3)

	var it, err = b.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = it.Close() })

	if !it.Seek(k2) || !bytes.Equal(it.KeyView(), k2) || !bytes.Equal(it.ValueView(), v2) {
		t.Fatalf("Seek(k2) failed: err=%v", it.Err())
	}
	if !it.Next() || !bytes.Equal(it.KeyView(), k3) || !bytes.Equal(it.ValueView(), v3) {
		t.Fatalf("Next after Seek(k2) failed: err=%v", it.Err())
	}
	if it.Next() || it.Err() != nil {
		t.Fatalf("expected exhaustion after k3, err=%v", it.Err())
	}

	if err = b.Delete(k2); err != nil {
		t.Fatalf("Delete k2: %v", err)
	}
	if _, err = b.Get(k2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get deleted k2 = %v, want ErrNotFound", err)
	}
}

func Test_Bucket_Concurrent(t *testing.T) {
	var (
		s = openTestStore(t, t.TempDir())
		b = s.Bucket("concurrent", "items")
	)

	const (
		workers = 4
		iters   = 40
	)

	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var sub = b.Bucket(fmt.Sprintf("w%d", id))
			for i := range iters {
				var key = []byte(fmt.Sprintf("k/%03d", i))
				var val = []byte(fmt.Sprintf("v/%d/%03d", id, i))
				if err := sub.Put(key, val); err != nil {
					t.Errorf("Put: %v", err)
					return
				}

				if err := sub.View(key, func(got []byte) error {
					if !bytes.Equal(got, val) {
						return fmt.Errorf("got %q, want %q", got, val)
					}
					return nil
				}); err != nil {
					t.Errorf("View: %v", err)
					return
				}

				if i%5 == 0 {
					var it, err = sub.ScanPrefix([]byte("k/"))
					if err != nil {
						t.Errorf("ScanPrefix: %v", err)
						return
					}
					for it.Next() {
						_ = it.KeyView()
						_ = it.ValueView()
					}
					if err = errors.Join(it.Err(), it.Close()); err != nil {
						t.Errorf("ScanPrefix close: %v", err)
						return
					}
				}
			}
		}(w)
	}

	wg.Wait()
}

func Test_Store_RootBucketIsolation(t *testing.T) {
	t.Run("buckets only leaves root scans empty", func(t *testing.T) {
		var (
			s      = openTestStore(t, t.TempDir())
			users  = s.Bucket("users")
			orders = s.Bucket("orders")
			nested = s.Bucket("tenant", "acme", "roles")
		)

		for _, item := range []struct {
			b   *Bucket
			key string
			val string
		}{
			{b: users, key: "alice", val: "u1"},
			{b: users, key: "bob", val: "u2"},
			{b: orders, key: "ord-1", val: "o1"},
			{b: nested, key: "admin", val: "r1"},
		} {
			if err := item.b.Put([]byte(item.key), []byte(item.val)); err != nil {
				t.Fatal(err)
			}
		}

		var it, err = s.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := collectIteratorKeys(t, it); len(got) != 0 {
			t.Fatalf("root Scan(nil, nil) = %q, want empty", got)
		}

		if it, err = s.ScanPrefix(nil); err != nil {
			t.Fatal(err)
		}
		if got := collectIteratorKeys(t, it); len(got) != 0 {
			t.Fatalf("root ScanPrefix(nil) = %q, want empty", got)
		}
	})

	t.Run("root keys isolated from buckets", func(t *testing.T) {
		var (
			s      = openTestStore(t, t.TempDir())
			users  = s.Bucket("users")
			orders = s.Bucket("orders")
			nested = s.Bucket("tenant", "acme", "roles")
		)

		for _, item := range []struct {
			b   *Bucket
			key string
			val string
		}{
			{b: users, key: "alice", val: "bucket-alice"},
			{b: orders, key: "ord-1", val: "bucket-order"},
			{b: nested, key: "admin", val: "bucket-admin"},
		} {
			if err := item.b.Put([]byte(item.key), []byte(item.val)); err != nil {
				t.Fatal(err)
			}
		}

		var rootKeys = []string{"", "alpha", "beta", "\xff\xff"}
		for _, k := range rootKeys {
			if err := s.Put([]byte(k), []byte("root:"+k)); err != nil {
				t.Fatal(err)
			}
		}

		var it, err = s.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := collectIteratorKeys(t, it); !slices.Equal(got, rootKeys) {
			t.Fatalf("root Scan(nil, nil) = %q, want %q", got, rootKeys)
		}

		for _, bucketKey := range []string{"alice", "ord-1", "admin"} {
			if _, err = s.Get([]byte(bucketKey)); !errors.Is(err, ErrNotFound) {
				t.Fatalf("root Get(%q) = %v, want ErrNotFound", bucketKey, err)
			}
			if err = s.View([]byte(bucketKey), func([]byte) error { return nil }); !errors.Is(err, ErrNotFound) {
				t.Fatalf("root View(%q) = %v, want ErrNotFound", bucketKey, err)
			}
		}

		// Raw framed bucket keys must not be accessible through root Store.Get.
		var rawFramed = frameBucketKey(users.prefix, []byte("alice"))
		if _, err = s.Get(rawFramed); !errors.Is(err, ErrNotFound) {
			t.Fatalf("root Get(rawFramed) = %v, want ErrNotFound", err)
		}
	})

	t.Run("empty Bucket matches root Store keyspace", func(t *testing.T) {
		var (
			s    = openTestStore(t, t.TempDir())
			root = s.Bucket()
		)

		if err := s.Put([]byte("from-store"), []byte("v1")); err != nil {
			t.Fatal(err)
		}
		if err := root.Put([]byte("from-bucket"), []byte("v2")); err != nil {
			t.Fatal(err)
		}

		assertBucketValue(t, root, []byte("from-store"), []byte("v1"))
		assertStoreValue(t, s, []byte("from-bucket"), []byte("v2"))

		var (
			storeIt  *Iterator
			bucketIt *Iterator
			err      error
		)

		if storeIt, err = s.Scan(nil, nil); err != nil {
			t.Fatal(err)
		}
		if bucketIt, err = root.Scan(nil, nil); err != nil {
			t.Fatal(err)
		}

		var (
			storeKeys  = collectIteratorKeys(t, storeIt)
			bucketKeys = collectIteratorKeys(t, bucketIt)
			want       = []string{"from-bucket", "from-store"}
		)

		if !slices.Equal(storeKeys, want) || !slices.Equal(bucketKeys, want) {
			t.Fatalf("keys mismatch: store=%q bucket=%q want=%q", storeKeys, bucketKeys, want)
		}

		if err = root.Delete([]byte("from-store")); err != nil {
			t.Fatal(err)
		}
		if _, err = s.Get([]byte("from-store")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get after root Bucket Delete = %v, want ErrNotFound", err)
		}
	})

	t.Run("mixed Batch writes commit atomically with isolation", func(t *testing.T) {
		var (
			s      = openTestStore(t, t.TempDir())
			users  = s.Bucket("users")
			nested = s.Bucket("tenant", "acme")
			batch  = NewBatch()
		)

		batch.Put([]byte("shared"), []byte("root-val"))
		batch.Put([]byte("root-only"), []byte("r1"))
		batch.Bucket().Put([]byte("root-via-empty-bucket"), []byte("r2"))
		batch.Bucket("users").Put([]byte("shared"), []byte("users-val"))
		batch.Bucket("tenant", "acme").Put([]byte("shared"), []byte("nested-val"))

		if err := s.Apply(batch); err != nil {
			t.Fatal(err)
		}

		assertStoreValue(t, s, []byte("shared"), []byte("root-val"))
		assertStoreValue(t, s, []byte("root-only"), []byte("r1"))
		assertStoreValue(t, s, []byte("root-via-empty-bucket"), []byte("r2"))
		assertBucketValue(t, users, []byte("shared"), []byte("users-val"))
		assertBucketValue(t, nested, []byte("shared"), []byte("nested-val"))

		var it, err = s.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var wantRoot = []string{"root-only", "root-via-empty-bucket", "shared"}
		if got := collectIteratorKeys(t, it); !slices.Equal(got, wantRoot) {
			t.Fatalf("root Scan = %q, want %q", got, wantRoot)
		}

		// Delete via mixed batch.
		batch.Reset()
		batch.Delete([]byte("shared"))
		batch.Bucket("users").Delete([]byte("shared"))
		if err = s.Apply(batch); err != nil {
			t.Fatal(err)
		}

		if _, err = s.Get([]byte("shared")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("root Get after Delete = %v, want ErrNotFound", err)
		}
		if _, err = users.Get([]byte("shared")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("users Get after Delete = %v, want ErrNotFound", err)
		}
		assertBucketValue(t, nested, []byte("shared"), []byte("nested-val"))
	})

	t.Run("large root keys above stack buffer size", func(t *testing.T) {
		var (
			s      = openTestStore(t, t.TempDir())
			bigKey = bytes.Repeat([]byte("k"), bucketKeyStackSize+128)
			bigVal = bytes.Repeat([]byte("v"), valuelog.InlineLimit+64)
		)

		if err := s.Put(bigKey, bigVal); err != nil {
			t.Fatal(err)
		}
		assertStoreValue(t, s, bigKey, bigVal)

		if err := s.View(bigKey, func(val []byte) error {
			if !bytes.Equal(val, bigVal) {
				return fmt.Errorf("View mismatch: got %d bytes, want %d", len(val), len(bigVal))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		if err := s.Read(bigKey, func(r io.ReadSeeker) error {
			var got, readErr = io.ReadAll(r)
			if readErr != nil {
				return readErr
			}
			if !bytes.Equal(got, bigVal) {
				return fmt.Errorf("Read mismatch: got %d bytes, want %d", len(got), len(bigVal))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		var it, err = s.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !it.Seek(bigKey) || !bytes.Equal(it.KeyView(), bigKey) || !bytes.Equal(it.ValueView(), bigVal) {
			t.Fatalf("Seek large root key failed: err=%v", it.Err())
		}
		if err = errors.Join(it.Err(), it.Close()); err != nil {
			t.Fatal(err)
		}

		if err = s.Delete(bigKey); err != nil {
			t.Fatal(err)
		}
		if _, err = s.Get(bigKey); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get after Delete = %v, want ErrNotFound", err)
		}
	})
}

func Test_Bucket_ZeroAlloc(t *testing.T) {
	var s, err = NewStoreWithOptions(t.TempDir(), Options{VerifyValueChecksum: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	const count = 128
	var (
		b         = s.Bucket("tenant", "items")
		batch     = NewBatch()
		bb        = batch.Bucket("tenant", "items")
		keys      = make([][]byte, count)
		valInline = bytes.Repeat([]byte{0x11}, 32)
		valExt    = bytes.Repeat([]byte{0x22}, 512)
	)

	for i := range count {
		keys[i] = []byte(fmt.Sprintf("k/%04d", i))
		switch i % 2 {
		case 0:
			batch.Put(keys[i], valInline)
			bb.Put(keys[i], valInline)
		default:
			batch.Put(keys[i], valExt)
			bb.Put(keys[i], valExt)
		}
	}

	if err = s.Apply(batch); err != nil {
		t.Fatal(err)
	}

	// Warm page cache for both root and bucket scans.
	for _, scan := range []func() (*Iterator, error){
		func() (*Iterator, error) { return s.Scan(nil, nil) },
		func() (*Iterator, error) { return b.Scan(nil, nil) },
	} {
		var warm *Iterator
		if warm, err = scan(); err != nil {
			t.Fatal(err)
		}
		for warm.Next() {
			_ = warm.KeyView()
			_ = warm.ValueView()
		}

		if err = errors.Join(warm.Err(), warm.Close()); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("Store.View", func(t *testing.T) {
		var total int
		var fn = func(val []byte) error {
			total += len(val)
			return nil
		}

		if err = s.View(keys[0], fn); err != nil {
			t.Fatal(err)
		}
		if err = s.View(keys[1], fn); err != nil {
			t.Fatal(err)
		}

		var allocs = testing.AllocsPerRun(100, func() {
			if err = s.View(keys[10], fn); err != nil {
				t.Fatal(err)
			}
			if err = s.View(keys[11], fn); err != nil {
				t.Fatal(err)
			}
		})
		if total == 0 {
			t.Fatal("expected non-zero bytes read")
		}
		if allocs != 0 {
			t.Fatalf("Store.View allocated %.2f allocs/op, want 0", allocs)
		}
	})

	t.Run("Store Iterator.Seek + KeyView + ValueView", func(t *testing.T) {
		var it *Iterator
		if it, err = s.Scan(nil, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if closeErr := it.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		})

		if !it.Seek(keys[10]) || !it.Seek(keys[111]) {
			t.Fatalf("warmup Seek failed: %v", it.Err())
		}

		var total int
		var allocs = testing.AllocsPerRun(100, func() {
			if !it.Seek(keys[12]) {
				t.Fatalf("Seek inline failed: %v", it.Err())
			}
			total += len(it.KeyView()) + len(it.ValueView())

			if !it.Seek(keys[101]) {
				t.Fatalf("Seek external failed: %v", it.Err())
			}
			total += len(it.KeyView()) + len(it.ValueView())
		})
		if total == 0 {
			t.Fatal("expected non-zero bytes read")
		}
		if allocs != 0 {
			t.Fatalf("Store Iterator.Seek allocated %.2f allocs/op, want 0", allocs)
		}
	})

	t.Run("Bucket.View", func(t *testing.T) {
		var total int
		var fn = func(val []byte) error {
			total += len(val)
			return nil
		}

		// Warmup inline and external lookups.
		if err = b.View(keys[0], fn); err != nil {
			t.Fatal(err)
		}
		if err = b.View(keys[1], fn); err != nil {
			t.Fatal(err)
		}

		var allocs = testing.AllocsPerRun(100, func() {
			if err = b.View(keys[10], fn); err != nil {
				t.Fatal(err)
			}
			if err = b.View(keys[11], fn); err != nil {
				t.Fatal(err)
			}
		})
		if total == 0 {
			t.Fatal("expected non-zero bytes read")
		}
		if allocs != 0 {
			t.Fatalf("Bucket.View allocated %.2f allocs/op, want 0", allocs)
		}
	})

	t.Run("Bucket Iterator.Seek + KeyView + ValueView", func(t *testing.T) {
		var it *Iterator
		if it, err = b.Scan(nil, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if closeErr := it.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		})

		// Warmup cursor stack and it.scratch.
		if !it.Seek(keys[10]) || !it.Seek(keys[111]) {
			t.Fatalf("warmup Seek failed: %v", it.Err())
		}

		var total int
		var allocs = testing.AllocsPerRun(100, func() {
			if !it.Seek(keys[12]) {
				t.Fatalf("Seek inline failed: %v", it.Err())
			}
			total += len(it.KeyView()) + len(it.ValueView())

			if !it.Seek(keys[101]) {
				t.Fatalf("Seek external failed: %v", it.Err())
			}
			total += len(it.KeyView()) + len(it.ValueView())
		})
		if total == 0 {
			t.Fatal("expected non-zero bytes read")
		}
		if allocs != 0 {
			t.Fatalf("Bucket Iterator.Seek allocated %.2f allocs/op, want 0", allocs)
		}
	})
}

func BenchmarkStore_View(b *testing.B) {
	var s, err = NewStoreWithOptions(b.TempDir(), Options{SyncMode: SyncNone})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })

	var key = []byte("user/000042")
	var val = bytes.Repeat([]byte("v"), 64)
	if err = s.Put(key, val); err != nil {
		b.Fatal(err)
	}

	var total int
	var fn = func(v []byte) error {
		total += len(v)
		return nil
	}

	if err = s.View(key, fn); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err = s.View(key, fn); err != nil {
			b.Fatal(err)
		}
	}

	if total == 0 {
		b.Fatal("expected non-zero bytes read")
	}
}

func BenchmarkBucket_View(b *testing.B) {
	var s, err = NewStoreWithOptions(b.TempDir(), Options{SyncMode: SyncNone})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })

	var (
		bucket = s.Bucket("tenant", "users")
		key    = []byte("user/000042")
		val    = bytes.Repeat([]byte("v"), 64)
	)

	if err = bucket.Put(key, val); err != nil {
		b.Fatal(err)
	}

	var total int
	var fn = func(v []byte) error {
		total += len(v)
		return nil
	}

	if err = bucket.View(key, fn); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err = bucket.View(key, fn); err != nil {
			b.Fatal(err)
		}
	}

	if total == 0 {
		b.Fatal("expected non-zero bytes read")
	}
}

func BenchmarkIterator_Seek(b *testing.B) {
	var s, err = NewStoreWithOptions(b.TempDir(), Options{SyncMode: SyncNone})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })

	const count = 256
	var (
		batch = NewBatch()
		keys  = make([][]byte, count)
		val   = bytes.Repeat([]byte("v"), 64)
	)

	for i := range count {
		keys[i] = []byte(fmt.Sprintf("k/%04d", i))
		batch.Put(keys[i], val)
	}

	if err = s.Apply(batch); err != nil {
		b.Fatal(err)
	}

	var it *Iterator
	if it, err = s.Scan(nil, nil); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = it.Close() })

	for i := range count {
		if !it.Seek(keys[i]) {
			b.Fatalf("warmup Seek failed: %v", it.Err())
		}
	}

	var total int
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !it.Seek(keys[i%count]) {
			b.Fatalf("Seek failed: %v", it.Err())
		}
		total += len(it.KeyView()) + len(it.ValueView())
	}

	if total == 0 {
		b.Fatal("expected non-zero bytes read")
	}
}

func BenchmarkBucket_Iterator_Seek(b *testing.B) {
	var s, err = NewStoreWithOptions(b.TempDir(), Options{SyncMode: SyncNone})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })

	const count = 256
	var (
		bucket = s.Bucket("tenant", "items")
		batch  = NewBatch()
		bb     = batch.Bucket("tenant", "items")
		keys   = make([][]byte, count)
		val    = bytes.Repeat([]byte("v"), 64)
	)

	for i := range count {
		keys[i] = []byte(fmt.Sprintf("k/%04d", i))
		bb.Put(keys[i], val)
	}

	if err = s.Apply(batch); err != nil {
		b.Fatal(err)
	}

	var it *Iterator
	if it, err = bucket.Scan(nil, nil); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = it.Close() })

	for i := range count {
		if !it.Seek(keys[i]) {
			b.Fatalf("warmup Seek failed: %v", it.Err())
		}
	}

	var total int
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !it.Seek(keys[i%count]) {
			b.Fatalf("Seek failed: %v", it.Err())
		}
		total += len(it.KeyView()) + len(it.ValueView())
	}

	if total == 0 {
		b.Fatal("expected non-zero bytes read")
	}
}

func assertBucketValue(t *testing.T, b *Bucket, key, want []byte) {
	t.Helper()

	var got, err = b.Get(key)
	if err != nil {
		t.Fatalf("Get(%q): %v", key, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("Get(%q) = %x, want %x", key, got, want)
	}

	if err = b.View(key, func(view []byte) error {
		if !bytes.Equal(view, want) {
			return fmt.Errorf("View(%q) = %x, want %x", key, view, want)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err = b.Read(key, func(r io.ReadSeeker) error {
		var readVal, readErr = io.ReadAll(r)
		if readErr != nil {
			return readErr
		}
		if !bytes.Equal(readVal, want) {
			return fmt.Errorf("Read(%q) = %x, want %x", key, readVal, want)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func collectIteratorKeys(t *testing.T, it *Iterator) (keys []string) {
	t.Helper()

	for it.Next() {
		keys = append(keys, string(it.KeyView()))
	}

	if err := errors.Join(it.Err(), it.Close()); err != nil {
		t.Fatalf("iterator error: %v", err)
	}

	return keys
}
