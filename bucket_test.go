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

	"github.com/mojura/kura/internal/disk"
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
			if err := tc.b.Read([]byte("k"), func(io.ReadSeeker) error { return nil }); !errors.Is(err, ErrClosed) {
				t.Fatalf("Read = %v, want ErrClosed", err)
			}
			if _, err := tc.b.Scan(nil, nil); !errors.Is(err, ErrClosed) {
				t.Fatalf("Scan = %v, want ErrClosed", err)
			}
			if _, err := tc.b.ScanPrefix(nil); !errors.Is(err, ErrClosed) {
				t.Fatalf("ScanPrefix = %v, want ErrClosed", err)
			}
			if err := tc.b.ScanBuckets(func(string, *Bucket) error { return nil }); !errors.Is(err, ErrClosed) {
				t.Fatalf("ScanBuckets = %v, want ErrClosed", err)
			}
			if err := tc.b.ScanBuckets(nil); !errors.Is(err, ErrClosed) {
				t.Fatalf("ScanBuckets(nil) = %v, want ErrClosed", err)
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

			var got = collectCursorKeys(t, it)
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

			var got = collectCursorKeys(t, it)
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
		var k, v = it.Next()
		if k == nil {
			t.Fatalf("missing entry %d: %v", i, it.Err())
		}

		if !bytes.Equal(k, keys[i]) || !bytes.Equal(v, vals[i]) {
			t.Fatalf("entry %d view mismatch: key=%q", i, k)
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

	if k, _ := it.Next(); k != nil || it.Err() != nil {
		t.Fatalf("expected exhaustion, err=%v", it.Err())
	}

	// Verify Seek forward, backward, between keys, and past bucket end.
	var seekIt *Cursor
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
		var k, v = seekIt.Seek(c.target)
		if k == nil {
			t.Fatalf("Seek(%q) = nil, err=%v", c.target, seekIt.Err())
		}

		if !bytes.Equal(k, keys[c.want]) || !bytes.Equal(v, vals[c.want]) {
			t.Fatalf("Seek(%q) landed on %q, want %q", c.target, k, keys[c.want])
		}
	}

	if k, _ := seekIt.Seek([]byte("z")); k != nil {
		t.Fatalf("Seek past bucket end returned non-nil: %q", k)
	}

	if k, _ := seekIt.Next(); k != nil || seekIt.Err() != nil {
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

	if k, v := it.Seek(k2); k == nil || !bytes.Equal(k, k2) || !bytes.Equal(v, v2) {
		t.Fatalf("Seek(k2) failed: err=%v", it.Err())
	}

	if k, v := it.Next(); k == nil || !bytes.Equal(k, k3) || !bytes.Equal(v, v3) {
		t.Fatalf("Next after Seek(k2) failed: err=%v", it.Err())
	}

	if k, _ := it.Next(); k != nil || it.Err() != nil {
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

				var got, err = sub.Get(key)
				if err != nil {
					t.Errorf("Get: %v", err)
					return
				}
				if !bytes.Equal(got, val) {
					t.Errorf("Get: got %q, want %q", got, val)
					return
				}

				if i%5 == 0 {
					var it, err = sub.ScanPrefix([]byte("k/"))
					if err != nil {
						t.Errorf("ScanPrefix: %v", err)
						return
					}
					for k, v := it.Next(); k != nil; k, v = it.Next() {
						_ = k
						_ = v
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
		if got := collectCursorKeys(t, it); len(got) != 0 {
			t.Fatalf("root Scan(nil, nil) = %q, want empty", got)
		}

		if it, err = s.ScanPrefix(nil); err != nil {
			t.Fatal(err)
		}
		if got := collectCursorKeys(t, it); len(got) != 0 {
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
		if got := collectCursorKeys(t, it); !slices.Equal(got, rootKeys) {
			t.Fatalf("root Scan(nil, nil) = %q, want %q", got, rootKeys)
		}

		for _, bucketKey := range []string{"alice", "ord-1", "admin"} {
			if _, err = s.Get([]byte(bucketKey)); !errors.Is(err, ErrNotFound) {
				t.Fatalf("root Get(%q) = %v, want ErrNotFound", bucketKey, err)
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
			storeIt  *Cursor
			bucketIt *Cursor
			err      error
		)

		if storeIt, err = s.Scan(nil, nil); err != nil {
			t.Fatal(err)
		}
		if bucketIt, err = root.Scan(nil, nil); err != nil {
			t.Fatal(err)
		}

		var (
			storeKeys  = collectCursorKeys(t, storeIt)
			bucketKeys = collectCursorKeys(t, bucketIt)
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
		if got := collectCursorKeys(t, it); !slices.Equal(got, wantRoot) {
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

		if err := s.viewRaw(frameBucketKey(rootBucketPrefix, bigKey), func(val []byte) error {
			if !bytes.Equal(val, bigVal) {
				return fmt.Errorf("viewRaw mismatch: got %d bytes, want %d", len(val), len(bigVal))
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
		if k, v := it.Seek(bigKey); k == nil || !bytes.Equal(k, bigKey) || !bytes.Equal(v, bigVal) {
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
	for _, scan := range []func() (*Cursor, error){
		func() (*Cursor, error) { return s.Scan(nil, nil) },
		func() (*Cursor, error) { return b.Scan(nil, nil) },
	} {
		var warm *Cursor
		if warm, err = scan(); err != nil {
			t.Fatal(err)
		}
		for k, v := warm.Next(); k != nil; k, v = warm.Next() {
			_ = k
			_ = v
		}

		if err = errors.Join(warm.Err(), warm.Close()); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("Store.viewRaw", func(t *testing.T) {
		var total int
		var fn = func(val []byte) error {
			total += len(val)
			return nil
		}

		var stackBuf [bucketKeyStackSize]byte
		if err = s.viewRaw(joinPrefix(&stackBuf, rootBucketPrefix, keys[0]), fn); err != nil {
			t.Fatal(err)
		}
		if err = s.viewRaw(joinPrefix(&stackBuf, rootBucketPrefix, keys[1]), fn); err != nil {
			t.Fatal(err)
		}

		var allocs = testing.AllocsPerRun(100, func() {
			if err = s.viewRaw(joinPrefix(&stackBuf, rootBucketPrefix, keys[10]), fn); err != nil {
				t.Fatal(err)
			}
			if err = s.viewRaw(joinPrefix(&stackBuf, rootBucketPrefix, keys[11]), fn); err != nil {
				t.Fatal(err)
			}
		})
		if total == 0 {
			t.Fatal("expected non-zero bytes read")
		}
		if allocs != 0 {
			t.Fatalf("Store.viewRaw allocated %.2f allocs/op, want 0", allocs)
		}
	})

	t.Run("Store Cursor.Seek + KeyView + ValueView", func(t *testing.T) {
		var it *Cursor
		if it, err = s.Scan(nil, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if closeErr := it.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		})

		if k1, _ := it.Seek(keys[10]); k1 == nil {
			t.Fatalf("warmup Seek failed: %v", it.Err())
		}

		if k2, _ := it.Seek(keys[111]); k2 == nil {
			t.Fatalf("warmup Seek failed: %v", it.Err())
		}

		var total int
		var allocs = testing.AllocsPerRun(100, func() {
			var k, v = it.Seek(keys[12])
			if k == nil {
				t.Fatalf("Seek inline failed: %v", it.Err())
			}

			total += len(k) + len(v)

			if k, v = it.Seek(keys[101]); k == nil {
				t.Fatalf("Seek external failed: %v", it.Err())
			}

			total += len(k) + len(v)
		})
		if total == 0 {
			t.Fatal("expected non-zero bytes read")
		}
		if allocs != 0 {
			t.Fatalf("Store Cursor.Seek allocated %.2f allocs/op, want 0", allocs)
		}
	})

	t.Run("Bucket.viewRaw", func(t *testing.T) {
		var total int
		var fn = func(val []byte) error {
			total += len(val)
			return nil
		}

		var stackBuf [bucketKeyStackSize]byte
		// Warmup inline and external lookups.
		if err = s.viewRaw(joinPrefix(&stackBuf, b.prefix, keys[0]), fn); err != nil {
			t.Fatal(err)
		}
		if err = s.viewRaw(joinPrefix(&stackBuf, b.prefix, keys[1]), fn); err != nil {
			t.Fatal(err)
		}

		var allocs = testing.AllocsPerRun(100, func() {
			if err = s.viewRaw(joinPrefix(&stackBuf, b.prefix, keys[10]), fn); err != nil {
				t.Fatal(err)
			}
			if err = s.viewRaw(joinPrefix(&stackBuf, b.prefix, keys[11]), fn); err != nil {
				t.Fatal(err)
			}
		})
		if total == 0 {
			t.Fatal("expected non-zero bytes read")
		}
		if allocs != 0 {
			t.Fatalf("Bucket.viewRaw allocated %.2f allocs/op, want 0", allocs)
		}
	})

	t.Run("Bucket Cursor.Seek + KeyView + ValueView", func(t *testing.T) {
		var it *Cursor
		if it, err = b.Scan(nil, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if closeErr := it.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		})

		// Warmup tree iterator stack and it.scratch.
		if k1, _ := it.Seek(keys[10]); k1 == nil {
			t.Fatalf("warmup Seek failed: %v", it.Err())
		}

		if k2, _ := it.Seek(keys[111]); k2 == nil {
			t.Fatalf("warmup Seek failed: %v", it.Err())
		}

		var total int
		var allocs = testing.AllocsPerRun(100, func() {
			var k, v = it.Seek(keys[12])
			if k == nil {
				t.Fatalf("Seek inline failed: %v", it.Err())
			}

			total += len(k) + len(v)

			if k, v = it.Seek(keys[101]); k == nil {
				t.Fatalf("Seek external failed: %v", it.Err())
			}

			total += len(k) + len(v)
		})
		if total == 0 {
			t.Fatal("expected non-zero bytes read")
		}
		if allocs != 0 {
			t.Fatalf("Bucket Cursor.Seek allocated %.2f allocs/op, want 0", allocs)
		}
	})
}

func Test_Store_ScanBuckets(t *testing.T) {
	type testcase struct {
		name  string
		setup func(t *testing.T, s *Store)
		want  []string
	}

	var tests = []testcase{
		{
			name:  "empty store",
			setup: func(t *testing.T, s *Store) {},
			want:  nil,
		},
		{
			name: "only root keys",
			setup: func(t *testing.T, s *Store) {
				if err := s.Put([]byte("k1"), []byte("v1")); err != nil {
					t.Fatal(err)
				}
				if err := s.Put([]byte("\x01k2"), []byte("v2")); err != nil {
					t.Fatal(err)
				}
			},
			want: nil,
		},
		{
			name: "three populated buckets",
			setup: func(t *testing.T, s *Store) {
				for _, name := range []string{"users", "orders", "events"} {
					if err := s.Bucket(name).Put([]byte("k"), []byte("v-"+name)); err != nil {
						t.Fatal(err)
					}
				}
			},
			// Framed key order sorts by uvarint length then bytes: users(5), events(6), orders(6).
			want: []string{"users", "events", "orders"},
		},
		{
			name: "intermediate bucket with only nested sub-bucket",
			setup: func(t *testing.T, s *Store) {
				if err := s.Bucket("a", "b", "c").Put([]byte("leaf"), []byte("val")); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"a"},
		},
		{
			name: "deleted bucket is omitted",
			setup: func(t *testing.T, s *Store) {
				if err := s.Bucket("keep").Put([]byte("k"), []byte("v")); err != nil {
					t.Fatal(err)
				}
				if err := s.Bucket("drop").Put([]byte("k"), []byte("v")); err != nil {
					t.Fatal(err)
				}
				if err := s.Bucket("drop").Delete([]byte("k")); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"keep"},
		},
		{
			name: "special bucket names",
			setup: func(t *testing.T, s *Store) {
				for _, name := range []string{"", "a\x00b", "\xff\xff", "z"} {
					if err := s.Bucket(name).Put([]byte("k"), []byte("v-"+name)); err != nil {
						t.Fatal(err)
					}
				}
			},
			want: []string{"", "z", "\xff\xff", "a\x00b"},
		},
		{
			name: "bucket with many keys skipped cleanly",
			setup: func(t *testing.T, s *Store) {
				var batch = NewBatch()
				var big = batch.Bucket("big")
				for i := range 1000 {
					big.Put([]byte(fmt.Sprintf("k/%04d", i)), []byte("v"))
				}

				batch.Bucket("aaa").Put([]byte("k"), []byte("v"))
				batch.Bucket("zzz").Put([]byte("k"), []byte("v"))
				if err := s.Apply(batch); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"aaa", "big", "zzz"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var s = openTestStore(t, t.TempDir())
			tt.setup(t, s)

			var (
				got  []string
				seen = make(map[string]*Bucket)
			)

			if err := s.ScanBuckets(func(name string, b *Bucket) error {
				got = append(got, name)
				seen[name] = b
				return nil
			}); err != nil {
				t.Fatalf("ScanBuckets: %v", err)
			}

			if !slices.Equal(got, tt.want) {
				t.Fatalf("ScanBuckets = %q, want %q", got, tt.want)
			}

			if tt.name == "three populated buckets" {
				for _, name := range tt.want {
					assertBucketValue(t, seen[name], []byte("k"), []byte("v-"+name))
				}

				var it, err = s.Scan(nil, nil)
				if err != nil {
					t.Fatalf("root Scan: %v", err)
				}
				if rootKeys := collectCursorKeys(t, it); len(rootKeys) != 0 {
					t.Fatalf("root Scan = %q, want empty", rootKeys)
				}
			}

			if tt.name == "special bucket names" {
				for _, name := range tt.want {
					assertBucketValue(t, seen[name], []byte("k"), []byte("v-"+name))
				}
			}
		})
	}

	t.Run("early termination on callback error", func(t *testing.T) {
		var (
			s       = openTestStore(t, t.TempDir())
			errStop = errors.New("stop scan")
			visited []string
		)

		for _, name := range []string{"a", "b", "c"} {
			if err := s.Bucket(name).Put([]byte("k"), []byte("v")); err != nil {
				t.Fatal(err)
			}
		}

		var err = s.ScanBuckets(func(name string, b *Bucket) error {
			visited = append(visited, name)
			if name == "b" {
				return errStop
			}
			return nil
		})
		if !errors.Is(err, errStop) {
			t.Fatalf("ScanBuckets err = %v, want %v", err, errStop)
		}
		if !slices.Equal(visited, []string{"a", "b"}) {
			t.Fatalf("visited = %q, want [a b]", visited)
		}
	})

	t.Run("nil callback and closed store", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		if err := s.Bucket("a").Put([]byte("k"), []byte("v")); err != nil {
			t.Fatal(err)
		}
		if err := s.ScanBuckets(nil); err != nil {
			t.Fatalf("ScanBuckets(nil) on open store = %v, want nil", err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if err := s.ScanBuckets(nil); !errors.Is(err, ErrClosed) {
			t.Fatalf("ScanBuckets(nil) on closed store = %v, want ErrClosed", err)
		}
		if err := s.ScanBuckets(func(string, *Bucket) error { return nil }); !errors.Is(err, ErrClosed) {
			t.Fatalf("ScanBuckets on closed store = %v, want ErrClosed", err)
		}
	})

	t.Run("concurrent writes during ScanBuckets", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		for i := range 10 {
			if err := s.Bucket(fmt.Sprintf("b%02d", i)).Put([]byte("k"), []byte("v")); err != nil {
				t.Fatal(err)
			}
		}

		var (
			wg   sync.WaitGroup
			errs = make(chan error, 8)
		)

		for g := range 4 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := range 50 {
					var b = s.Bucket(fmt.Sprintf("w%d-%02d", id, i%10))
					if err := b.Put([]byte(fmt.Sprintf("k%d", i)), []byte("val")); err != nil {
						errs <- err
						return
					}
					if i%5 == 0 {
						if err := b.Delete([]byte(fmt.Sprintf("k%d", i))); err != nil {
							errs <- err
							return
						}
					}
				}
			}(g)
		}

		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 30 {
					if err := s.ScanBuckets(func(name string, b *Bucket) error {
						var it, err = b.Scan(nil, nil)
						if err != nil {
							return err
						}
						for k, _ := it.Next(); k != nil; k, _ = it.Next() {
							_ = k
						}

						return errors.Join(it.Err(), it.Close())
					}); err != nil {
						errs <- err
						return
					}
				}
			}()
		}

		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("concurrent ScanBuckets error: %v", err)
		}
	})
}

func Test_Bucket_ScanBuckets(t *testing.T) {
	type testcase struct {
		name   string
		setup  func(t *testing.T, s *Store)
		target []string
		want   []string
	}

	var tests = []testcase{
		{
			name:   "empty bucket",
			setup:  func(t *testing.T, s *Store) {},
			target: []string{"empty"},
			want:   nil,
		},
		{
			name: "direct keys only",
			setup: func(t *testing.T, s *Store) {
				if err := s.Bucket("only-keys").Put([]byte("k1"), []byte("v1")); err != nil {
					t.Fatal(err)
				}
			},
			target: []string{"only-keys"},
			want:   nil,
		},
		{
			name: "nested chain a/b/c from a",
			setup: func(t *testing.T, s *Store) {
				if err := s.Bucket("a", "b", "c").Put([]byte("leaf"), []byte("val")); err != nil {
					t.Fatal(err)
				}
			},
			target: []string{"a"},
			want:   []string{"b"},
		},
		{
			name: "nested chain a/b/c from a/b",
			setup: func(t *testing.T, s *Store) {
				if err := s.Bucket("a", "b", "c").Put([]byte("leaf"), []byte("val")); err != nil {
					t.Fatal(err)
				}
			},
			target: []string{"a", "b"},
			want:   []string{"c"},
		},
		{
			name: "sibling isolation with direct keys and sub-buckets",
			setup: func(t *testing.T, s *Store) {
				if err := s.Bucket("p").Put([]byte("direct"), []byte("v")); err != nil {
					t.Fatal(err)
				}
				if err := s.Bucket("p", "c1").Put([]byte("k"), []byte("v1")); err != nil {
					t.Fatal(err)
				}
				if err := s.Bucket("p", "c2", "deep").Put([]byte("k"), []byte("v2")); err != nil {
					t.Fatal(err)
				}
				if err := s.Bucket("q", "other").Put([]byte("k"), []byte("v3")); err != nil {
					t.Fatal(err)
				}
			},
			target: []string{"p"},
			want:   []string{"c1", "c2"},
		},
		{
			name: "special child names under parent bucket",
			setup: func(t *testing.T, s *Store) {
				var p = s.Bucket("parent")
				for _, name := range []string{"", "a\x00b", "\xff\xff"} {
					if err := p.Bucket(name).Put([]byte("k"), []byte("v-"+name)); err != nil {
						t.Fatal(err)
					}
				}
			},
			target: []string{"parent"},
			want:   []string{"", "\xff\xff", "a\x00b"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var s = openTestStore(t, t.TempDir())
			tt.setup(t, s)

			var got []string
			if err := s.Bucket(tt.target...).ScanBuckets(func(name string, b *Bucket) error {
				got = append(got, name)
				return nil
			}); err != nil {
				t.Fatalf("Bucket.ScanBuckets: %v", err)
			}

			if !slices.Equal(got, tt.want) {
				t.Fatalf("Bucket.ScanBuckets = %q, want %q", got, tt.want)
			}
		})
	}

	t.Run("recursive ScanBuckets with nested Scan and snapshot isolation", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		if err := s.Bucket("a", "b", "c").Put([]byte("k1"), []byte("v1")); err != nil {
			t.Fatal(err)
		}
		if err := s.Bucket("a", "d").Put([]byte("k2"), []byte("v2")); err != nil {
			t.Fatal(err)
		}

		var (
			paths     []string
			walk      func(prefix string, b *Bucket) error
			wroteOnce bool
		)

		walk = func(prefix string, b *Bucket) error {
			var it, err = b.Scan(nil, nil)
			if err != nil {
				return err
			}

			for _, k := range collectCursorKeys(t, it) {
				paths = append(paths, prefix+":"+k)
			}

			return b.ScanBuckets(func(name string, child *Bucket) error {
				if !wroteOnce {
					wroteOnce = true
					// Concurrent write during outer scan must not deadlock and must not
					// appear in the outer scan's already-captured snapshot.
					if putErr := s.Bucket("z-after").Put([]byte("late"), []byte("val")); putErr != nil {
						return putErr
					}
				}
				return walk(prefix+"/"+name, child)
			})
		}

		var rootBuckets []string
		if err := s.ScanBuckets(func(name string, child *Bucket) error {
			rootBuckets = append(rootBuckets, name)
			return walk(name, child)
		}); err != nil {
			t.Fatalf("recursive ScanBuckets: %v", err)
		}

		if !slices.Equal(rootBuckets, []string{"a"}) {
			t.Fatalf("outer ScanBuckets = %q, want [a] (snapshot isolation)", rootBuckets)
		}

		var wantPaths = []string{"a/b/c:k1", "a/d:k2"}
		if !slices.Equal(paths, wantPaths) {
			t.Fatalf("recursive paths = %q, want %q", paths, wantPaths)
		}

		// Subsequent scan sees the newly written bucket.
		var after []string
		if err := s.ScanBuckets(func(name string, child *Bucket) error {
			after = append(after, name)
			return nil
		}); err != nil {
			t.Fatalf("post-write ScanBuckets: %v", err)
		}
		if !slices.Equal(after, []string{"a", "z-after"}) {
			t.Fatalf("post-write ScanBuckets = %q, want [a z-after]", after)
		}
	})

	t.Run("early termination on callback error", func(t *testing.T) {
		var (
			s       = openTestStore(t, t.TempDir())
			p       = s.Bucket("p")
			errStop = errors.New("stop child scan")
			visited []string
		)

		for _, name := range []string{"c1", "c2", "c3"} {
			if err := p.Bucket(name).Put([]byte("k"), []byte("v")); err != nil {
				t.Fatal(err)
			}
		}

		var err = p.ScanBuckets(func(name string, b *Bucket) error {
			visited = append(visited, name)
			return errStop
		})
		if !errors.Is(err, errStop) {
			t.Fatalf("Bucket.ScanBuckets err = %v, want %v", err, errStop)
		}
		if !slices.Equal(visited, []string{"c1"}) {
			t.Fatalf("visited = %q, want [c1]", visited)
		}
	})

	t.Run("nil callback on open bucket", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		var p = s.Bucket("p")
		if err := p.Bucket("c").Put([]byte("k"), []byte("v")); err != nil {
			t.Fatal(err)
		}
		if err := p.ScanBuckets(nil); err != nil {
			t.Fatalf("Bucket.ScanBuckets(nil) = %v, want nil", err)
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

	var stackBuf [bucketKeyStackSize]byte
	if err = s.viewRaw(joinPrefix(&stackBuf, rootBucketPrefix, key), fn); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err = s.viewRaw(joinPrefix(&stackBuf, rootBucketPrefix, key), fn); err != nil {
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

	var stackBuf [bucketKeyStackSize]byte
	if err = s.viewRaw(joinPrefix(&stackBuf, bucket.prefix, key), fn); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err = s.viewRaw(joinPrefix(&stackBuf, bucket.prefix, key), fn); err != nil {
			b.Fatal(err)
		}
	}

	if total == 0 {
		b.Fatal("expected non-zero bytes read")
	}
}

func BenchmarkCursor_Seek(b *testing.B) {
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

	var it *Cursor
	if it, err = s.Scan(nil, nil); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = it.Close() })

	for i := range count {
		if k, _ := it.Seek(keys[i]); k == nil {
			b.Fatalf("warmup Seek failed: %v", it.Err())
		}
	}

	var total int
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var k, v = it.Seek(keys[i%count])
		if k == nil {
			b.Fatalf("Seek failed: %v", it.Err())
		}

		total += len(k) + len(v)
	}

	if total == 0 {
		b.Fatal("expected non-zero bytes read")
	}
}

func BenchmarkBucket_Cursor_Seek(b *testing.B) {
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

	var it *Cursor
	if it, err = bucket.Scan(nil, nil); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = it.Close() })

	for i := range count {
		if k, _ := it.Seek(keys[i]); k == nil {
			b.Fatalf("warmup Seek failed: %v", it.Err())
		}
	}

	var total int
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var k, v = it.Seek(keys[i%count])
		if k == nil {
			b.Fatalf("Seek failed: %v", it.Err())
		}

		total += len(k) + len(v)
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

func collectCursorKeys(t *testing.T, it *Cursor) (keys []string) {
	t.Helper()

	for k, _ := it.Next(); k != nil; k, _ = it.Next() {
		keys = append(keys, string(k))
	}

	if err := errors.Join(it.Err(), it.Close()); err != nil {
		t.Fatalf("cursor error: %v", err)
	}

	return keys
}

func Test_Bucket_LastAndPrev(t *testing.T) {
	var s = openTestStore(t, t.TempDir())
	for _, kv := range []struct{ k, v string }{
		{"root-a", "ra"},
		{"root-z", "rz"},
	} {
		if err := s.Put([]byte(kv.k), []byte(kv.v)); err != nil {
			t.Fatal(err)
		}
	}

	var b = s.Bucket("users")
	for _, kv := range []struct{ k, v string }{
		{"", "empty"},
		{"a", "va"},
		{"p-1", "vp1"},
		{"p-2", "vp2"},
		{"z", "vz"},
	} {
		if err := b.Put([]byte(kv.k), []byte(kv.v)); err != nil {
			t.Fatal(err)
		}
	}

	// Sibling and nested child buckets must not leak into b's reverse scans.
	if err := b.Bucket("roles").Put([]byte("admin"), []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := s.Bucket("zzzz").Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}

	var collectReverse = func(t *testing.T, it *Cursor) (pairs []string) {
		t.Helper()
		for k, v := it.Last(); k != nil; k, v = it.Prev() {
			pairs = append(pairs, string(k)+"="+string(v))
		}

		if err := errors.Join(it.Err(), it.Close()); err != nil {
			t.Fatal(err)
		}

		return pairs
	}

	t.Run("full bucket reverse scan", func(t *testing.T) {
		var it, err = b.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		var got = collectReverse(t, it)
		var want = []string{"z=vz", "p-2=vp2", "p-1=vp1", "a=va", "=empty"}
		if !slices.Equal(got, want) {
			t.Fatalf("bucket reverse Scan = %q, want %q", got, want)
		}
	})

	t.Run("bounded bucket reverse scan", func(t *testing.T) {
		var it, err = b.Scan([]byte("a"), []byte("p-2"))
		if err != nil {
			t.Fatal(err)
		}

		var got = collectReverse(t, it)
		var want = []string{"p-1=vp1", "a=va"}
		if !slices.Equal(got, want) {
			t.Fatalf("bounded bucket reverse Scan = %q, want %q", got, want)
		}
	})

	t.Run("bucket ScanPrefix reverse", func(t *testing.T) {
		var it, err = b.ScanPrefix([]byte("p-"))
		if err != nil {
			t.Fatal(err)
		}

		var got = collectReverse(t, it)
		var want = []string{"p-2=vp2", "p-1=vp1"}
		if !slices.Equal(got, want) {
			t.Fatalf("bucket reverse ScanPrefix = %q, want %q", got, want)
		}
	})

	t.Run("bucket direction switch", func(t *testing.T) {
		var it, err = b.Scan([]byte("a"), []byte("z"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = it.Close() })

		if k, _ := it.Seek([]byte("p-1")); k == nil || string(k) != "p-1" {
			t.Fatalf("Seek(p-1) = (%q, %v)", k, it.Err())
		}

		if k, _ := it.Prev(); k == nil || string(k) != "a" {
			t.Fatalf("Prev() = (%q, %v)", k, it.Err())
		}

		if k, _ := it.Prev(); k != nil || it.Err() != nil {
			t.Fatalf("Prev before start = %q or err=%v", k, it.Err())
		}

		if it, err = b.Scan([]byte("a"), []byte("z")); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = it.Close() })

		if k, _ := it.Last(); k == nil || string(k) != "p-2" {
			t.Fatalf("Last() = (%q, %v)", k, it.Err())
		}

		if k, _ := it.Prev(); k == nil || string(k) != "p-1" {
			t.Fatalf("Prev() = (%q, %v)", k, it.Err())
		}

		if k, _ := it.Next(); k == nil || string(k) != "p-2" {
			t.Fatalf("Next() = (%q, %v)", k, it.Err())
		}

		if k, _ := it.Next(); k != nil || it.Err() != nil {
			t.Fatalf("Next past end = %q or err=%v", k, it.Err())
		}
	})
}

func Test_DeleteBucket(t *testing.T) {
	var dir = t.TempDir()
	var s = openTestStore(t, dir)

	var seed = func(t *testing.T) {
		t.Helper()
		if err := s.Put([]byte("rk"), []byte("rv")); err != nil {
			t.Fatal(err)
		}

		if err := s.Bucket("a").Put([]byte("k1"), []byte("v1")); err != nil {
			t.Fatal(err)
		}

		if err := s.Bucket("a", "sub").Put([]byte("sk1"), []byte("sv1")); err != nil {
			t.Fatal(err)
		}

		if err := s.Bucket("a", "sub", "deep").Put([]byte("dk1"), []byte("dv1")); err != nil {
			t.Fatal(err)
		}

		if err := s.Bucket("a", "sib").Put([]byte("sibk"), []byte("sibv")); err != nil {
			t.Fatal(err)
		}

		if err := s.Bucket("aa").Put([]byte("aak"), []byte("aav")); err != nil {
			t.Fatal(err)
		}

		if err := s.Bucket("b").Put([]byte("bk"), []byte("bv")); err != nil {
			t.Fatal(err)
		}
	}

	seed(t)

	// Calling DeleteBucket with no args on Store/Tx is a safe no-op.
	if err := s.DeleteBucket(); err != nil {
		t.Fatalf("Store.DeleteBucket() = %v, want nil", err)
	}

	if err := s.Update(func(tx *Tx) error {
		return tx.DeleteBucket()
	}); err != nil {
		t.Fatalf("Tx.DeleteBucket() = %v, want nil", err)
	}

	if got, err := s.Get([]byte("rk")); err != nil || string(got) != "rv" {
		t.Fatalf("root key after no-op DeleteBucket = (%q, %v)", got, err)
	}

	// Read-only Tx rejects DeleteBucket.
	if err := s.View(func(tx *Tx) error {
		if err := tx.DeleteBucket("a"); !errors.Is(err, ErrTxNotWritable) {
			return fmt.Errorf("Tx.DeleteBucket on read-only = %v, want ErrTxNotWritable", err)
		}

		if err := tx.Bucket("a").DeleteBucket("sub"); !errors.Is(err, ErrTxNotWritable) {
			return fmt.Errorf("TxBucket.DeleteBucket on read-only = %v, want ErrTxNotWritable", err)
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Rollback preserves committed bucket data.
	var wantRollback = errors.New("rollback")
	if err := s.Update(func(tx *Tx) error {
		if err := tx.DeleteBucket("a"); err != nil {
			return err
		}

		if _, err := tx.Bucket("a").Get([]byte("k1")); !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("RYOW Get after DeleteBucket = %v, want ErrNotFound", err)
		}

		return wantRollback
	}); !errors.Is(err, wantRollback) {
		t.Fatalf("Update rollback err = %v, want %v", err, wantRollback)
	}

	if got, err := s.Bucket("a", "sub", "deep").Get([]byte("dk1")); err != nil || string(got) != "dv1" {
		t.Fatalf("deep key after rollback = (%q, %v)", got, err)
	}

	// Tx.DeleteBucket clears both committed and uncommitted buffered writes, and allows re-Put.
	if err := s.Update(func(tx *Tx) error {
		if err := tx.Bucket("a", "sub").Put([]byte("buffered"), []byte("tmp")); err != nil {
			return err
		}

		if err := tx.Bucket("a").DeleteBucket("sub"); err != nil {
			return err
		}

		if _, err := tx.Bucket("a", "sub").Get([]byte("sk1")); !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("committed sub key still visible: %v", err)
		}

		if _, err := tx.Bucket("a", "sub").Get([]byte("buffered")); !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("buffered sub key still visible: %v", err)
		}

		if _, err := tx.Bucket("a", "sub", "deep").Get([]byte("dk1")); !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("deep sub key still visible: %v", err)
		}

		// Parent and sibling sub-bucket remain intact.
		if got, err := tx.Bucket("a").Get([]byte("k1")); err != nil || string(got) != "v1" {
			return fmt.Errorf("parent key = (%q, %v)", got, err)
		}

		if got, err := tx.Bucket("a", "sib").Get([]byte("sibk")); err != nil || string(got) != "sibv" {
			return fmt.Errorf("sibling sub key = (%q, %v)", got, err)
		}

		// Re-Put into deleted bucket within the same Tx.
		return tx.Bucket("a", "sub").Put([]byte("fresh"), []byte("new"))
	}); err != nil {
		t.Fatal(err)
	}

	if got, err := s.Bucket("a", "sub").Get([]byte("fresh")); err != nil || string(got) != "new" {
		t.Fatalf("fresh key after commit = (%q, %v)", got, err)
	}

	if _, err := s.Bucket("a", "sub").Get([]byte("sk1")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted sk1 = %v, want ErrNotFound", err)
	}

	// Bucket.DeleteBucket() deletes self and descendants without touching siblings ("aa", "b") or root.
	if err := s.Bucket("a").DeleteBucket(); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Bucket("a").Get([]byte("k1")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a/k1 = %v, want ErrNotFound", err)
	}

	if _, err := s.Bucket("a", "sub").Get([]byte("fresh")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a/sub/fresh = %v, want ErrNotFound", err)
	}

	if _, err := s.Bucket("a", "sib").Get([]byte("sibk")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a/sib/sibk = %v, want ErrNotFound", err)
	}

	if got, err := s.Bucket("aa").Get([]byte("aak")); err != nil || string(got) != "aav" {
		t.Fatalf("aa/aak = (%q, %v), want aav", got, err)
	}

	if got, err := s.Bucket("b").Get([]byte("bk")); err != nil || string(got) != "bv" {
		t.Fatalf("b/bk = (%q, %v), want bv", got, err)
	}

	if got, err := s.Get([]byte("rk")); err != nil || string(got) != "rv" {
		t.Fatalf("root rk = (%q, %v), want rv", got, err)
	}

	// Store.DeleteBucket removes "b" and is idempotent on absent buckets.
	if err := s.DeleteBucket("b"); err != nil {
		t.Fatal(err)
	}

	if err := s.DeleteBucket("does-not-exist"); err != nil {
		t.Fatal(err)
	}

	// Verify durability across reopen.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Closed store and nil/detached bucket error paths.
	if err := s.DeleteBucket("aa"); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Store.DeleteBucket = %v, want ErrClosed", err)
	}

	var nilBucket *Bucket
	if err := nilBucket.DeleteBucket("aa"); !errors.Is(err, ErrClosed) {
		t.Fatalf("nil Bucket.DeleteBucket = %v, want ErrClosed", err)
	}

	var nilTxBucket *TxBucket
	if err := nilTxBucket.DeleteBucket("aa"); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("nil TxBucket.DeleteBucket = %v, want ErrTxClosed", err)
	}

	s = openTestStore(t, dir)
	if _, err := s.Bucket("a").Get([]byte("k1")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reopened a/k1 = %v, want ErrNotFound", err)
	}

	if _, err := s.Bucket("b").Get([]byte("bk")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reopened b/bk = %v, want ErrNotFound", err)
	}

	if got, err := s.Bucket("aa").Get([]byte("aak")); err != nil || string(got) != "aav" {
		t.Fatalf("reopened aa/aak = (%q, %v), want aav", got, err)
	}
}

func Test_ForEach(t *testing.T) {
	var s = openTestStore(t, t.TempDir())
	for _, kv := range [][2]string{{"k2", "v2"}, {"k1", "v1"}, {"k3", "v3"}} {
		if err := s.Put([]byte(kv[0]), []byte("root-"+kv[1])); err != nil {
			t.Fatal(err)
		}

		if err := s.Bucket("users").Put([]byte(kv[0]), []byte("bkt-"+kv[1])); err != nil {
			t.Fatal(err)
		}
	}

	// Sub-bucket entries must not leak into parent ForEach.
	if err := s.Bucket("users", "meta").Put([]byte("k0"), []byte("child")); err != nil {
		t.Fatal(err)
	}

	var collect = func(forEach func(func(k, v []byte) error) error) (out []string) {
		t.Helper()
		if err := forEach(func(k, v []byte) error {
			out = append(out, string(k)+"="+string(v))
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		return out
	}

	if got := collect(s.ForEach); !slices.Equal(got, []string{"k1=root-v1", "k2=root-v2", "k3=root-v3"}) {
		t.Fatalf("Store.ForEach = %q", got)
	}

	if got := collect(s.Bucket("users").ForEach); !slices.Equal(got, []string{"k1=bkt-v1", "k2=bkt-v2", "k3=bkt-v3"}) {
		t.Fatalf("Bucket.ForEach = %q", got)
	}

	// Early stop error propagation.
	var stopErr = errors.New("stop")
	var seen int
	if err := s.Bucket("users").ForEach(func(k, v []byte) error {
		seen++
		return stopErr
	}); !errors.Is(err, stopErr) || seen != 1 {
		t.Fatalf("early stop = (%v, seen=%d), want (%v, 1)", err, seen, stopErr)
	}

	// Nil callback is a safe no-op.
	if err := s.ForEach(nil); err != nil {
		t.Fatalf("Store.ForEach(nil) = %v, want nil", err)
	}

	// Tx and TxBucket RYOW visibility + early stop + nil fn.
	if err := s.Update(func(tx *Tx) error {
		if err := tx.Delete([]byte("k2")); err != nil {
			return err
		}

		if err := tx.Put([]byte("k4"), []byte("root-v4")); err != nil {
			return err
		}

		if err := tx.Bucket("users").Delete([]byte("k1")); err != nil {
			return err
		}

		if err := tx.Bucket("users").Put([]byte("k4"), []byte("bkt-v4")); err != nil {
			return err
		}

		if err := tx.ForEach(nil); err != nil {
			return err
		}

		if got := collect(tx.ForEach); !slices.Equal(got, []string{"k1=root-v1", "k3=root-v3", "k4=root-v4"}) {
			return fmt.Errorf("Tx.ForEach = %q", got)
		}

		if got := collect(tx.Bucket("users").ForEach); !slices.Equal(got, []string{"k2=bkt-v2", "k3=bkt-v3", "k4=bkt-v4"}) {
			return fmt.Errorf("TxBucket.ForEach = %q", got)
		}

		if err := tx.Bucket("users").ForEach(func(k, v []byte) error {
			return stopErr
		}); !errors.Is(err, stopErr) {
			return fmt.Errorf("TxBucket.ForEach stop = %v, want %v", err, stopErr)
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Closed/nil receiver error paths.
	var nilBucket *Bucket
	if err := nilBucket.ForEach(func(k, v []byte) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Fatalf("nil Bucket.ForEach = %v, want ErrClosed", err)
	}

	var nilTxBucket *TxBucket
	if err := nilTxBucket.ForEach(func(k, v []byte) error { return nil }); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("nil TxBucket.ForEach = %v, want ErrTxClosed", err)
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	if err := s.ForEach(func(k, v []byte) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Store.ForEach = %v, want ErrClosed", err)
	}
}

func Test_DeleteBucketAndForEach_ErrorPaths(t *testing.T) {
	var s = openTestStore(t, t.TempDir())
	for i := range 200 {
		var key = []byte(fmt.Sprintf("k/%04d", i))
		if err := s.Bucket("multi").Put(key, []byte("val")); err != nil {
			t.Fatal(err)
		}
	}

	// Closed Tx and nil Tx error paths.
	var closedTx *Tx
	if err := s.View(func(tx *Tx) error {
		closedTx = tx
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := closedTx.DeleteBucket("multi"); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("closed Tx.DeleteBucket = %v, want ErrTxClosed", err)
	}

	if err := closedTx.ForEach(func(k, v []byte) error { return nil }); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("closed Tx.ForEach = %v, want ErrTxClosed", err)
	}

	var nilTx *Tx
	if err := nilTx.DeleteBucket("multi"); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("nil Tx.DeleteBucket = %v, want ErrTxClosed", err)
	}

	if err := nilTx.ForEach(func(k, v []byte) error { return nil }); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("nil Tx.ForEach = %v, want ErrTxClosed", err)
	}

	// Injected read errors on MakeIterator (Store.ForEach, Tx.ForEach, Tx.DeleteBucket).
	var (
		g        = s.live.Load().generation
		origRead = g.read
		wantErr  = errors.New("injected read error")
	)

	g.read = func(uint64) (*disk.Page, error) {
		return nil, wantErr
	}
	defer func() { g.read = origRead }()

	if err := s.ForEach(func(k, v []byte) error { return nil }); !errors.Is(err, wantErr) {
		t.Fatalf("Store.ForEach read err = %v, want %v", err, wantErr)
	}

	if err := s.View(func(tx *Tx) error {
		if err := tx.ForEach(func(k, v []byte) error { return nil }); !errors.Is(err, wantErr) {
			return fmt.Errorf("Tx.ForEach read err = %v, want %v", err, wantErr)
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.Update(func(tx *Tx) error {
		if err := tx.DeleteBucket("multi"); !errors.Is(err, wantErr) {
			return fmt.Errorf("Tx.DeleteBucket MakeIterator err = %v, want %v", err, wantErr)
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Injected read error mid-iteration during Tx.DeleteBucket (it.Next leaf transition).
	var reads int
	g.read = func(offset uint64) (*disk.Page, error) {
		reads++
		if reads > 2 {
			return nil, wantErr
		}

		return origRead(offset)
	}

	if err := s.Update(func(tx *Tx) error {
		return tx.DeleteBucket("multi")
	}); !errors.Is(err, wantErr) {
		t.Fatalf("Tx.DeleteBucket Next err = %v, want %v", err, wantErr)
	}
}
