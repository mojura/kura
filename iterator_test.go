package kura

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

func Test_Store_ScanBounds(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	for _, key := range []string{"", "a", "aa", "ab", "az", "b", "c", "\xff"} {
		if err := s.Put([]byte(key), []byte(key)); err != nil {
			t.Fatal(err)
		}
	}

	var tests = []struct {
		name       string
		start, end []byte
		want       []string
	}{
		{name: "unbounded", want: []string{"", "a", "aa", "ab", "az", "b", "c", "\xff"}},
		{name: "empty key", start: []byte{}, end: []byte{0}, want: []string{""}},
		{name: "empty upper bound", end: []byte{}},
		{name: "prefix", start: []byte("a"), end: []byte("b"), want: []string{"a", "aa", "ab", "az"}},
		{name: "seek between keys", start: []byte("ac"), end: []byte("c"), want: []string{"az", "b"}},
		{name: "exclusive upper bound", end: []byte("a"), want: []string{""}},
		{name: "unbounded end", start: []byte("b"), want: []string{"b", "c", "\xff"}},
		{name: "equal bounds", start: []byte("a"), end: []byte("a")},
		{name: "reversed bounds", start: []byte("z"), end: []byte("a")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(subtest *testing.T) {
			upper := bytes.Clone(tt.end)
			it, err := s.Scan(tt.start, upper)
			if err != nil {
				subtest.Fatal(err)
			}
			clear(upper)
			var keys []string
			for it.Next() {
				if !bytes.Equal(it.Key(), it.Value()) {
					subtest.Error("value does not match key")
				}
				keys = append(keys, string(it.Key()))
				clear(it.Key())
				clear(it.Value())
			}

			if err = errors.Join(it.Err(), it.Close()); err != nil {
				subtest.Fatal(err)
			}
			if !slices.Equal(keys, tt.want) {
				subtest.Fatalf("keys = %q, want %q", keys, tt.want)
			}
		})
	}
}

func Test_Store_SnapshotIsolation(t *testing.T) {
	const readers, count = 6, 320
	s := openTestStore(t, t.TempDir())
	var before = bytes.Repeat([]byte{1}, valuelog.InlineLimit)
	var after = bytes.Repeat([]byte{2}, 512)
	var changes []tree.Mutation
	for i := 0; i < count; i++ {
		changes = append(changes, tree.Mutation{Key: []byte(fmt.Sprintf("%03d", i)), Value: before})
	}

	if err := s.write(changes); err != nil {
		t.Fatal(err)
	}
	var (
		ready = make(chan struct{}, readers)
		done  = make(chan struct{})
		wg    sync.WaitGroup
	)

	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			it, err := s.Scan([]byte("001"), []byte("319"))
			ready <- struct{}{}
			if err != nil {
				t.Error(err)
				return
			}
			defer func() {
				if closeErr := it.Close(); closeErr != nil {
					t.Error(closeErr)
				}
			}()
			for j := 1; j < count-1; j++ {
				if j == count/2 {
					<-done
				}
				if !it.Next() || string(it.Key()) != fmt.Sprintf("%03d", j) || !bytes.Equal(it.Value(), before) {
					t.Errorf("old snapshot entry %d missing or incorrect: %v", j, it.Err())
					return
				}
			}

			if it.Next() || it.Err() != nil {
				t.Errorf("expected clean exhaustion of old snapshot: %v", it.Err())
			}
		}()
	}

	for i := 0; i < readers; i++ {
		<-ready
	}

	for i := range changes {
		changes[i].Value = after
		changes[i].Remove = i%2 == 1
	}

	err := s.write(changes)
	close(done)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	assertStoreValue(t, s, []byte("318"), after)
	if _, err = s.Get([]byte("001")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("new reader found deleted Key: %v", err)
	}
}

func Test_Store_CloseWithPinnedIterator(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	if _, err := NewStore(dir); !errors.Is(err, ErrStoreLocked) {
		t.Fatalf("second NewStore returned %v, want ErrStoreLocked", err)
	}
	var value = bytes.Repeat([]byte{1}, 512)
	if err := s.Put([]byte("old"), value); err != nil {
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
	var g = it.generation
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Get([]byte("old")); !errors.Is(err, ErrClosed) {
		t.Fatalf("Get on closed store returned %v, want ErrClosed", err)
	}
	reopened := openTestStore(t, dir)
	if err = reopened.Delete([]byte("old")); err != nil {
		t.Fatal(err)
	}
	if !it.Next() || string(it.Key()) != "old" || !bytes.Equal(it.Value(), value) {
		t.Fatalf("pinned iterator lost its entry: %v", it.Err())
	}
	if it.Next() || it.Err() != nil || g.refCount() != 0 || !g.closed.Load() {
		t.Fatalf("iterator did not release its generation: %v", it.Err())
	}
}

func Test_Iterator_CloseEarly(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	if err := s.write([]tree.Mutation{
		{Key: []byte{0, 0xff}, Value: []byte("first")},
		{Key: []byte{0x80}, Value: []byte("second")},
	}); err != nil {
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
	if !it.Next() {
		t.Fatalf("first scan entry missing: %v", it.Err())
	}

	var key, value = it.Key(), it.Value()
	var generation = it.generation
	if err = it.Close(); err != nil {
		t.Fatal(err)
	}
	if it.Next() || it.Err() != nil || it.Key() != nil || it.Value() != nil {
		t.Fatalf("closed iterator retained a result or returned an error: %v", it.Err())
	}
	if refs := generation.refCount(); refs != 1 {
		t.Fatalf("generation has %d references after early close, want only the store reference", refs)
	}
	if !bytes.Equal(key, []byte{0, 0xff}) || string(value) != "first" {
		t.Fatalf("retained scan result = %x, %q", key, value)
	}
}

func Test_Iterator_OwnedResults(t *testing.T) {
	var tests = []struct {
		name  string
		key   []byte
		value []byte
	}{
		{name: "empty key and value"},
		{name: "empty key", value: []byte("value")},
		{name: "empty key external", value: bytes.Repeat([]byte{4}, valuelog.InlineLimit+1)},
		{name: "empty value", key: []byte("key")},
		{name: "inline limit", key: []byte("key1"), value: bytes.Repeat([]byte{1}, valuelog.InlineLimit)},
		{name: "external", key: []byte("key1"), value: bytes.Repeat([]byte{2}, valuelog.InlineLimit+1)},
		{name: "maximum key", key: bytes.Repeat([]byte{'a'}, tree.MaxKeySize-len(rootBucketPrefix)), value: []byte{3}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := openTestStore(t, t.TempDir())
			if err := s.write([]tree.Mutation{{Key: tt.key, Value: tt.value}, {Key: []byte("z"), Value: []byte("next")}}); err != nil {
				t.Fatal(err)
			}
			previous, err := s.Get(tt.key)
			if err != nil {
				t.Fatal(err)
			}
			var it *Iterator
			if it, err = s.Scan(nil, nil); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if closeErr := it.Close(); closeErr != nil {
					t.Error(closeErr)
				}
			})
			if !it.Next() {
				t.Fatalf("first entry missing: %v", it.Err())
			}
			var key, value = it.Key(), it.Value()
			if key == nil || value == nil || !bytes.Equal(key, tt.key) || !bytes.Equal(value, tt.value) {
				t.Fatalf("unexpected scan entry %q = %q", key, value)
			}
			if cap(key) != len(key) || cap(value) != len(value) {
				t.Fatalf("scan capacities = (%d, %d), want (%d, %d)", cap(key), cap(value), len(key), len(value))
			}
			var extendedKey, extendedValue = append(key, 'k'), append(value, 'v')
			if !bytes.Equal(key, tt.key) || !bytes.Equal(value, tt.value) ||
				extendedKey[len(key)] != 'k' || extendedValue[len(value)] != 'v' {
				t.Fatal("append changed the other scan result")
			}
			var wantKey, wantValue = bytes.Clone(tt.key), bytes.Clone(tt.value)
			if len(key) != 0 {
				key[0] ^= 1
				wantKey[0] ^= 1
			}
			if len(value) != 0 {
				value[0] ^= 1
				wantValue[0] ^= 1
			}
			assertStoreValue(t, s, tt.key, tt.value)
			if err = s.Put(tt.key, []byte("replacement")); err != nil {
				t.Fatal(err)
			}
			assertStoreValue(t, s, tt.key, []byte("replacement"))
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			if !it.Next() || string(it.Key()) != "z" || string(it.Value()) != "next" {
				t.Fatalf("pinned iterator lost its next entry: %v", it.Err())
			}
			if it.Next() || it.Err() != nil {
				t.Fatalf("expected clean exhaustion: %v", it.Err())
			}
			if !bytes.Equal(previous, tt.value) || !bytes.Equal(key, wantKey) || !bytes.Equal(value, wantValue) {
				t.Fatal("retained read results changed after commit, close, or iterator advancement")
			}
		})
	}
}

func Test_prefixEnd(t *testing.T) {
	var tests = []struct {
		name   string
		prefix []byte
		want   []byte
	}{
		{name: "nil", prefix: nil, want: nil},
		{name: "empty", prefix: []byte{}, want: nil},
		{name: "single zero", prefix: []byte{0x00}, want: []byte{0x01}},
		{name: "normal", prefix: []byte("abc"), want: []byte("abd")},
		{name: "trailing 0xff", prefix: []byte{0x01, 0xff}, want: []byte{0x02}},
		{name: "multiple trailing 0xff", prefix: []byte{0x01, 0x02, 0xff, 0xff}, want: []byte{0x01, 0x03}},
		{name: "single 0xff", prefix: []byte{0xff}, want: nil},
		{name: "all 0xff", prefix: []byte{0xff, 0xff}, want: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var orig = bytes.Clone(tt.prefix)
			var got = prefixEnd(tt.prefix)
			if !bytes.Equal(got, tt.want) || (got == nil) != (tt.want == nil) {
				t.Fatalf("prefixEnd(%x) = %x (nil=%t), want %x (nil=%t)", tt.prefix, got, got == nil, tt.want, tt.want == nil)
			}
			if !bytes.Equal(tt.prefix, orig) {
				t.Fatalf("prefixEnd mutated input: got %x, want %x", tt.prefix, orig)
			}
		})
	}
}

func Test_Store_ScanPrefix(t *testing.T) {
	var s = openTestStore(t, t.TempDir())
	var allKeys = []string{
		"",
		"a",
		"aa",
		"ab",
		"b",
		"\x01\xfe",
		"\x01\xff",
		"\x01\xff\x00",
		"\x02",
		"\xff",
		"\xff\x00",
		"\xff\xff",
		"\xff\xff\x01",
	}

	for _, key := range allKeys {
		if err := s.Put([]byte(key), []byte("val:"+key)); err != nil {
			t.Fatal(err)
		}
	}

	var tests = []struct {
		name   string
		prefix []byte
		want   []string
	}{
		{
			name:   "matching subset",
			prefix: []byte("a"),
			want:   []string{"a", "aa", "ab"},
		},
		{
			name:   "empty nil prefix scans all",
			prefix: nil,
			want: []string{
				"",
				"\x01\xfe",
				"\x01\xff",
				"\x01\xff\x00",
				"\x02",
				"a",
				"aa",
				"ab",
				"b",
				"\xff",
				"\xff\x00",
				"\xff\xff",
				"\xff\xff\x01",
			},
		},
		{
			name:   "empty slice prefix scans all",
			prefix: []byte{},
			want: []string{
				"",
				"\x01\xfe",
				"\x01\xff",
				"\x01\xff\x00",
				"\x02",
				"a",
				"aa",
				"ab",
				"b",
				"\xff",
				"\xff\x00",
				"\xff\xff",
				"\xff\xff\x01",
			},
		},
		{
			name:   "prefix with trailing 0xff",
			prefix: []byte{0x01, 0xff},
			want:   []string{"\x01\xff", "\x01\xff\x00"},
		},
		{
			name:   "all 0xff prefix",
			prefix: []byte{0xff, 0xff},
			want:   []string{"\xff\xff", "\xff\xff\x01"},
		},
		{
			name:   "non-matching prefix",
			prefix: []byte("missing"),
			want:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var it, err = s.ScanPrefix(tt.prefix)
			if err != nil {
				t.Fatal(err)
			}

			var got []string
			for it.Next() {
				got = append(got, string(it.KeyView()))
				if wantVal := "val:" + string(it.KeyView()); string(it.ValueView()) != wantVal {
					t.Fatalf("value = %q, want %q", it.ValueView(), wantVal)
				}
			}

			if err = errors.Join(it.Err(), it.Close()); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("keys = %q, want %q", got, tt.want)
			}
		})
	}

	t.Run("closed store", func(t *testing.T) {
		var closedStore = openTestStore(t, t.TempDir())
		if err := closedStore.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := closedStore.ScanPrefix([]byte("a")); !errors.Is(err, ErrClosed) {
			t.Fatalf("ScanPrefix on closed store = %v, want ErrClosed", err)
		}
	})
}

func Test_Iterator_Seek(t *testing.T) {
	var s = openTestStore(t, t.TempDir())
	var batch = NewBatch()
	const count = 200
	var keys = make([][]byte, count)
	var vals = make([][]byte, count)

	for i := range count {
		keys[i] = []byte(fmt.Sprintf("k/%04d", i*2))
		switch i % 2 {
		case 0:
			vals[i] = []byte(fmt.Sprintf("inline-%04d", i))
		default:
			vals[i] = bytes.Repeat([]byte{byte(i)}, valuelog.InlineLimit+32+(i%17))
		}
		batch.Put(keys[i], vals[i])
	}

	if err := s.Apply(batch); err != nil {
		t.Fatal(err)
	}

	t.Run("forward backward exact gaps and bounds", func(t *testing.T) {
		var it, err = s.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if closeErr := it.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		})

		var assertAt = func(seekKey []byte, idx int) {
			t.Helper()
			if !it.Seek(seekKey) {
				t.Fatalf("Seek(%q) returned false, err=%v", seekKey, it.Err())
			}
			if !bytes.Equal(it.KeyView(), keys[idx]) || !bytes.Equal(it.ValueView(), vals[idx]) {
				t.Fatalf("Seek(%q) views = (%q, len=%d), want (%q, len=%d)",
					seekKey, it.KeyView(), len(it.ValueView()), keys[idx], len(vals[idx]))
			}
			if !bytes.Equal(it.Key(), keys[idx]) || !bytes.Equal(it.Value(), vals[idx]) {
				t.Fatalf("Seek(%q) owned = (%q, len=%d), want (%q, len=%d)",
					seekKey, it.Key(), len(it.Value()), keys[idx], len(vals[idx]))
			}
		}

		// Exact match (inline and external), backward, forward, between keys, before first.
		assertAt(keys[150], 150)
		assertAt(keys[15], 15)
		assertAt([]byte("k/0101"), 51) // between k/0100 (idx 50) and k/0102 (idx 51)
		assertAt([]byte("a"), 0)       // before first key
		assertAt(keys[199], 199)       // last key (external)
		assertAt(keys[0], 0)           // back to first key (inline)

		// Idiomatic loop starting from Seek.
		var collected []string
		for ok := it.Seek(keys[195]); ok; ok = it.Next() {
			collected = append(collected, string(it.KeyView()))
		}

		if it.Err() != nil {
			t.Fatalf("loop err = %v", it.Err())
		}

		var wantTail = []string{"k/0390", "k/0392", "k/0394", "k/0396", "k/0398"}
		if !slices.Equal(collected, wantTail) {
			t.Fatalf("idiomatic Seek loop = %q, want %q", collected, wantTail)
		}
	})

	t.Run("past last key", func(t *testing.T) {
		var it, err = s.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = it.Close() })

		if !it.Seek(keys[10]) {
			t.Fatalf("initial Seek failed: %v", it.Err())
		}
		if it.Seek([]byte("z")) {
			t.Fatalf("Seek past last key returned true: %q", it.KeyView())
		}
		if it.Next() || it.Err() != nil {
			t.Fatalf("Next after Seek past last key: ok=true or err=%v", it.Err())
		}
	})

	t.Run("respects end bound", func(t *testing.T) {
		var it, err = s.Scan(keys[5], keys[20])
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = it.Close() })

		if !it.Seek(keys[10]) || !bytes.Equal(it.KeyView(), keys[10]) {
			t.Fatalf("Seek inside range failed: err=%v", it.Err())
		}

		// Seeking >= end must return false and leave subsequent Next() returning false.
		if it.Seek(keys[20]) {
			t.Fatalf("Seek at end bound returned true: %q", it.KeyView())
		}
		if it.Next() || it.Err() != nil {
			t.Fatalf("Next after Seek >= end returned true or err=%v", it.Err())
		}
	})

	t.Run("between key landing at or past end", func(t *testing.T) {
		var it, err = s.Scan(nil, []byte("k/0019"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = it.Close() })

		// k/0018 < k/0019 < k/0020; seeking to k/0018b (< end) lands on k/0020 (>= end).
		if it.Seek([]byte("k/0018b")) {
			t.Fatalf("Seek landing >= end returned true: %q", it.KeyView())
		}
		if it.Next() || it.Err() != nil {
			t.Fatalf("Next after Seek landing >= end returned true or err=%v", it.Err())
		}
	})

	t.Run("closed iterator", func(t *testing.T) {
		var it, err = s.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = it.Close(); err != nil {
			t.Fatal(err)
		}
		if it.Seek(keys[0]) || it.Err() != nil {
			t.Fatalf("Seek on closed iterator returned true or err=%v", it.Err())
		}
	})

	t.Run("empty store", func(t *testing.T) {
		var emptyStore = openTestStore(t, t.TempDir())
		var it, err = emptyStore.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = it.Close() })

		if it.Seek([]byte("a")) || it.Next() || it.Err() != nil {
			t.Fatalf("Seek on empty store returned true or err=%v", it.Err())
		}
	})
}

func Test_Iterator_SeekZeroAlloc(t *testing.T) {
	var s, err = NewStoreWithOptions(t.TempDir(), Options{VerifyValueChecksum: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	const count = 256
	var (
		batch     = NewBatch()
		keys      = make([][]byte, count)
		valInline = bytes.Repeat([]byte{0x11}, 32)
		valExt    = bytes.Repeat([]byte{0x22}, 512)
	)

	for i := range count {
		keys[i] = []byte(fmt.Sprintf("k/%04d", i))
		switch i % 2 {
		case 0:
			batch.Put(keys[i], valInline)
		default:
			batch.Put(keys[i], valExt)
		}
	}

	if err = s.Apply(batch); err != nil {
		t.Fatal(err)
	}

	// Warm page cache before measuring Seek allocations.
	var warm *Iterator
	if warm, err = s.Scan(nil, nil); err != nil {
		t.Fatal(err)
	}
	for warm.Next() {
		_ = warm.KeyView()
		_ = warm.ValueView()
	}

	if err = errors.Join(warm.Err(), warm.Close()); err != nil {
		t.Fatal(err)
	}

	var it *Iterator
	if it, err = s.Scan(nil, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := it.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	// Warm cursor stack and it.scratch on both inline and external entries.
	if !it.Seek(keys[10]) || !it.Seek(keys[201]) {
		t.Fatalf("warmup Seek failed: %v", it.Err())
	}

	var total int
	var allocs = testing.AllocsPerRun(100, func() {
		if !it.Seek(keys[12]) {
			t.Fatalf("Seek inline failed: %v", it.Err())
		}
		total += len(it.KeyView()) + len(it.ValueView())

		if !it.Seek(keys[211]) {
			t.Fatalf("Seek external failed: %v", it.Err())
		}
		total += len(it.KeyView()) + len(it.ValueView())

		if !it.Seek(keys[44]) {
			t.Fatalf("Seek backward inline failed: %v", it.Err())
		}
		total += len(it.KeyView()) + len(it.ValueView())

		if !it.Seek(keys[133]) {
			t.Fatalf("Seek forward external failed: %v", it.Err())
		}
		total += len(it.KeyView()) + len(it.ValueView())
	})
	if total == 0 {
		t.Fatal("expected non-zero bytes read")
	}
	if allocs != 0 {
		t.Fatalf("Iterator.Seek + KeyView + ValueView allocated %.2f allocs/op, want 0", allocs)
	}
}

func Test_Iterator_LastAndPrev(t *testing.T) {
	t.Run("scan bounds", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		for _, key := range []string{"", "a", "aa", "ab", "az", "b", "c", "\xff"} {
			if err := s.Put([]byte(key), []byte(key)); err != nil {
				t.Fatal(err)
			}
		}

		var tests = []struct {
			name       string
			start, end []byte
			want       []string
		}{
			{name: "unbounded", want: []string{"\xff", "c", "b", "az", "ab", "aa", "a", ""}},
			{name: "empty key", start: []byte{}, end: []byte{0}, want: []string{""}},
			{name: "empty upper bound", end: []byte{}},
			{name: "range", start: []byte("a"), end: []byte("b"), want: []string{"az", "ab", "aa", "a"}},
			{name: "gap bounds", start: []byte("ac"), end: []byte("c"), want: []string{"b", "az"}},
			{name: "exclusive upper bound", end: []byte("a"), want: []string{""}},
			{name: "unbounded end", start: []byte("b"), want: []string{"\xff", "c", "b"}},
			{name: "below range only", start: []byte("d"), end: []byte("e")},
			{name: "equal bounds", start: []byte("a"), end: []byte("a")},
			{name: "reversed bounds", start: []byte("z"), end: []byte("a")},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				var it, err = s.Scan(tt.start, tt.end)
				if err != nil {
					t.Fatal(err)
				}

				var keys []string
				for ok := it.Last(); ok; ok = it.Prev() {
					if !bytes.Equal(it.Key(), it.Value()) {
						t.Error("value does not match key")
					}

					keys = append(keys, string(it.Key()))
					clear(it.Key())
					clear(it.Value())
				}

				if err = errors.Join(it.Err(), it.Close()); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(keys, tt.want) {
					t.Fatalf("keys = %q, want %q", keys, tt.want)
				}
			})
		}
	})

	t.Run("scan prefix", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		var allKeys = []string{
			"",
			"a",
			"aa",
			"ab",
			"b",
			"\x01\xfe",
			"\x01\xff",
			"\x01\xff\x00",
			"\x02",
			"\xff",
			"\xff\x00",
			"\xff\xff",
			"\xff\xff\x01",
		}

		for _, key := range allKeys {
			if err := s.Put([]byte(key), []byte("val:"+key)); err != nil {
				t.Fatal(err)
			}
		}

		var tests = []struct {
			name   string
			prefix []byte
			want   []string
		}{
			{
				name:   "matching subset",
				prefix: []byte("a"),
				want:   []string{"ab", "aa", "a"},
			},
			{
				name:   "prefix with trailing 0xff",
				prefix: []byte{0x01, 0xff},
				want:   []string{"\x01\xff\x00", "\x01\xff"},
			},
			{
				name:   "all 0xff prefix",
				prefix: []byte{0xff, 0xff},
				want:   []string{"\xff\xff\x01", "\xff\xff"},
			},
			{
				name:   "non-matching prefix",
				prefix: []byte("missing"),
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				var it, err = s.ScanPrefix(tt.prefix)
				if err != nil {
					t.Fatal(err)
				}

				var got []string
				for ok := it.Last(); ok; ok = it.Prev() {
					got = append(got, string(it.KeyView()))
					if wantVal := "val:" + string(it.KeyView()); string(it.ValueView()) != wantVal {
						t.Fatalf("value = %q, want %q", it.ValueView(), wantVal)
					}
				}

				if err = errors.Join(it.Err(), it.Close()); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(got, tt.want) {
					t.Fatalf("keys = %q, want %q", got, tt.want)
				}
			})
		}
	})

	t.Run("empty and single entry lifecycle", func(t *testing.T) {
		var empty = openTestStore(t, t.TempDir())
		var it, err = empty.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if it.Last() || it.Err() != nil || it.Key() != nil || it.Value() != nil {
			t.Fatalf("empty Last() = ok or err=%v", it.Err())
		}
		if it.Prev() || it.Err() != nil {
			t.Fatalf("empty Prev() after Last() = ok or err=%v", it.Err())
		}

		if it, err = empty.Scan(nil, nil); err != nil {
			t.Fatal(err)
		}
		if it.Prev() || it.Err() != nil {
			t.Fatalf("Prev() before positioning on empty store = ok or err=%v", it.Err())
		}

		var single = openTestStore(t, t.TempDir())
		if err = single.Put([]byte("only"), []byte("val")); err != nil {
			t.Fatal(err)
		}

		// Prev before positioning returns false and releases snapshot.
		if it, err = single.Scan(nil, nil); err != nil {
			t.Fatal(err)
		}
		var g = it.generation
		if it.Prev() || it.Err() != nil {
			t.Fatalf("Prev() before positioning = ok or err=%v", it.Err())
		}
		if g.refCount() != 1 {
			t.Fatalf("generation refs after unpositioned Prev() = %d, want 1", g.refCount())
		}

		// Last -> Prev exhausts and releases snapshot even after Store.Close.
		if it, err = single.Scan(nil, nil); err != nil {
			t.Fatal(err)
		}
		g = it.generation
		if err = single.Close(); err != nil {
			t.Fatal(err)
		}
		if !it.Last() || string(it.Key()) != "only" || string(it.Value()) != "val" {
			t.Fatalf("Last() on single entry = (%q, %q, %v)", it.Key(), it.Value(), it.Err())
		}
		if it.Prev() || it.Err() != nil || g.refCount() != 0 || !g.closed.Load() {
			t.Fatalf("Prev() exhaustion did not release generation: err=%v refs=%d closed=%t", it.Err(), g.refCount(), g.closed.Load())
		}
	})

	t.Run("closed iterator and unmarshal checksum", func(t *testing.T) {
		var s, err = NewStoreWithOptions(t.TempDir(), Options{VerifyValueChecksum: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })

		const count = 250
		var (
			batch = NewBatch()
			recs  = make([]testRecord, count)
			keys  = make([][]byte, count)
		)

		for i := range count {
			keys[i] = []byte(fmt.Sprintf("r/%04d", i))
			var payload = []byte("small")
			if i%2 == 1 {
				payload = bytes.Repeat([]byte{byte(i)}, valuelog.InlineLimit+64)
			}
			recs[i] = testRecord{ID: uint64(i), Name: string(keys[i]), Active: i%3 == 0, Payload: payload}
			if err = batch.PutValue(keys[i], &recs[i]); err != nil {
				t.Fatal(err)
			}
		}

		if err = s.Apply(batch); err != nil {
			t.Fatal(err)
		}

		var it *Iterator
		if it, err = s.Scan(nil, nil); err != nil {
			t.Fatal(err)
		}

		var idx = count - 1
		for ok := it.Last(); ok; ok = it.Prev() {
			var got testRecord
			if decErr := it.UnmarshalValue(&got); decErr != nil || !got.equal(recs[idx]) {
				t.Fatalf("UnmarshalValue(%d) = (%+v, %v), want %+v", idx, got, decErr, recs[idx])
			}
			if !bytes.Equal(it.KeyView(), keys[idx]) {
				t.Fatalf("KeyView(%d) = %q, want %q", idx, it.KeyView(), keys[idx])
			}

			idx--
		}

		if idx != -1 || it.Err() != nil {
			t.Fatalf("reverse scan ended at idx=%d, err=%v", idx, it.Err())
		}
		if it.Last() || it.Prev() || it.Err() != nil {
			t.Fatalf("exhausted iterator returned true or err=%v", it.Err())
		}

		if it, err = s.Scan(nil, nil); err != nil {
			t.Fatal(err)
		}
		if err = it.Close(); err != nil {
			t.Fatal(err)
		}
		if it.Last() || it.Prev() || it.Err() != nil {
			t.Fatalf("closed iterator returned true or err=%v", it.Err())
		}
	})
}

func Test_Iterator_DirectionSwitching(t *testing.T) {
	var s, err = NewStoreWithOptions(t.TempDir(), Options{VerifyValueChecksum: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	const count = 200
	var (
		batch = NewBatch()
		keys  = make([][]byte, count)
		vals  = make([][]byte, count)
	)

	for i := range count {
		keys[i] = []byte(fmt.Sprintf("k/%04d", i*2))
		switch i % 2 {
		case 0:
			vals[i] = []byte(fmt.Sprintf("inline-%04d", i))
		default:
			vals[i] = bytes.Repeat([]byte{byte(i)}, valuelog.InlineLimit+48)
		}

		batch.Put(keys[i], vals[i])
	}

	if err = s.Apply(batch); err != nil {
		t.Fatal(err)
	}

	var assertEntry = func(t *testing.T, it *Iterator, idx int) {
		t.Helper()
		if !bytes.Equal(it.KeyView(), keys[idx]) || !bytes.Equal(it.ValueView(), vals[idx]) {
			t.Fatalf("entry view = (%q, len=%d), want (%q, len=%d)", it.KeyView(), len(it.ValueView()), keys[idx], len(vals[idx]))
		}
		if !bytes.Equal(it.Key(), keys[idx]) || !bytes.Equal(it.Value(), vals[idx]) {
			t.Fatalf("entry copy = (%q, len=%d), want (%q, len=%d)", it.Key(), len(it.Value()), keys[idx], len(vals[idx]))
		}
	}

	t.Run("bounded Next Prev Seek Last alternation", func(t *testing.T) {
		// Range [keys[10], keys[190]) excludes keys[0..9] and keys[190..199].
		var it, scanErr = s.Scan(keys[10], keys[190])
		if scanErr != nil {
			t.Fatal(scanErr)
		}
		t.Cleanup(func() { _ = it.Close() })

		if !it.Next() {
			t.Fatalf("first Next failed: %v", it.Err())
		}
		assertEntry(t, it, 10)
		if !it.Next() {
			t.Fatalf("second Next failed: %v", it.Err())
		}
		assertEntry(t, it, 11)
		if !it.Prev() {
			t.Fatalf("Prev from 11 failed: %v", it.Err())
		}
		assertEntry(t, it, 10)
		if !it.Next() {
			t.Fatalf("Next from 10 failed: %v", it.Err())
		}
		assertEntry(t, it, 11)

		// Seek to gap between keys[99] and keys[100], then Prev -> Next.
		if !it.Seek([]byte("k/0199")) {
			t.Fatalf("Seek gap failed: %v", it.Err())
		}
		assertEntry(t, it, 100)
		if !it.Prev() {
			t.Fatalf("Prev after Seek failed: %v", it.Err())
		}
		assertEntry(t, it, 99)
		if !it.Next() {
			t.Fatalf("Next after Prev failed: %v", it.Err())
		}
		assertEntry(t, it, 100)

		// Seek below start clamps to start (keys[10]).
		if !it.Seek(keys[2]) {
			t.Fatalf("Seek below start failed: %v", it.Err())
		}
		assertEntry(t, it, 10)

		// Last -> Prev -> Next stays below end bound (keys[190]).
		if !it.Last() {
			t.Fatalf("Last failed: %v", it.Err())
		}
		assertEntry(t, it, 189)
		if !it.Prev() {
			t.Fatalf("Prev from Last failed: %v", it.Err())
		}
		assertEntry(t, it, 188)
		if !it.Next() {
			t.Fatalf("Next from 188 failed: %v", it.Err())
		}
		assertEntry(t, it, 189)

		// Next past end bound exhausts cleanly.
		if it.Next() || it.Err() != nil {
			t.Fatalf("Next past end = true or err=%v", it.Err())
		}
	})

	t.Run("Prev off start bound exhausts cleanly", func(t *testing.T) {
		var it, scanErr = s.Scan(keys[10], keys[20])
		if scanErr != nil {
			t.Fatal(scanErr)
		}
		t.Cleanup(func() { _ = it.Close() })

		if !it.Next() {
			t.Fatalf("Next failed: %v", it.Err())
		}
		assertEntry(t, it, 10)
		if it.Prev() || it.Err() != nil {
			t.Fatalf("Prev before start bound = true or err=%v", it.Err())
		}
	})

	t.Run("zero-alloc Last and Prev", func(t *testing.T) {
		var it, scanErr = s.Scan(nil, nil)
		if scanErr != nil {
			t.Fatal(scanErr)
		}
		t.Cleanup(func() { _ = it.Close() })

		// Warm cursor stack and scratch for inline and external entries.
		if !it.Last() || !it.Prev() || !it.Prev() {
			t.Fatalf("warmup Last/Prev failed: %v", it.Err())
		}

		var total int
		var allocs = testing.AllocsPerRun(100, func() {
			if !it.Last() {
				t.Fatalf("Last failed: %v", it.Err())
			}
			total += len(it.KeyView()) + len(it.ValueView())

			if !it.Prev() {
				t.Fatalf("Prev inline failed: %v", it.Err())
			}
			total += len(it.KeyView()) + len(it.ValueView())

			if !it.Prev() {
				t.Fatalf("Prev external failed: %v", it.Err())
			}
			total += len(it.KeyView()) + len(it.ValueView())

			if !it.Next() {
				t.Fatalf("Next after Prev failed: %v", it.Err())
			}
			total += len(it.KeyView()) + len(it.ValueView())
		})
		if total == 0 {
			t.Fatal("expected non-zero bytes read")
		}
		if allocs != 0 {
			t.Fatalf("Iterator.Last/Prev/Next allocated %.2f allocs/op, want 0", allocs)
		}
	})
}
