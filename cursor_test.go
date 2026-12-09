package kura

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

var _ interface {
	Seek(seekTo []byte) (key, value []byte)
	First() (key, value []byte)
	Next() (key, value []byte)
	Prev() (key, value []byte)
	Last() (key, value []byte)
} = (*Cursor)(nil)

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
			for k, _ := it.Next(); k != nil; k, _ = it.Next() {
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

				if k, _ := it.Next(); k == nil || string(it.Key()) != fmt.Sprintf("%03d", j) || !bytes.Equal(it.Value(), before) {
					t.Errorf("old snapshot entry %d missing or incorrect: %v", j, it.Err())
					return
				}
			}

			if k, _ := it.Next(); k != nil || it.Err() != nil {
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

func Test_Store_CloseWithPinnedCursor(t *testing.T) {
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
	if k, _ := it.Next(); k == nil || string(it.Key()) != "old" || !bytes.Equal(it.Value(), value) {
		t.Fatalf("pinned cursor lost its entry: %v", it.Err())
	}

	if k, _ := it.Next(); k != nil || it.Err() != nil || g.refCount() != 0 || !g.closed.Load() {
		t.Fatalf("cursor did not release its generation: %v", it.Err())
	}
}

func Test_Cursor_CloseEarly(t *testing.T) {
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
	if k, _ := it.Next(); k == nil {
		t.Fatalf("first scan entry missing: %v", it.Err())
	}

	var key, value = it.Key(), it.Value()
	var generation = it.generation
	if err = it.Close(); err != nil {
		t.Fatal(err)
	}

	if k, _ := it.Next(); k != nil || it.Err() != nil || it.Key() != nil || it.Value() != nil {
		t.Fatalf("closed cursor retained a result or returned an error: %v", it.Err())
	}
	if refs := generation.refCount(); refs != 1 {
		t.Fatalf("generation has %d references after early close, want only the store reference", refs)
	}
	if !bytes.Equal(key, []byte{0, 0xff}) || string(value) != "first" {
		t.Fatalf("retained scan result = %x, %q", key, value)
	}
}

func Test_Cursor_OwnedResults(t *testing.T) {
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
			var it *Cursor
			if it, err = s.Scan(nil, nil); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if closeErr := it.Close(); closeErr != nil {
					t.Error(closeErr)
				}
			})
			if k, _ := it.Next(); k == nil {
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
			if k, _ := it.Next(); k == nil || string(it.Key()) != "z" || string(it.Value()) != "next" {
				t.Fatalf("pinned cursor lost its next entry: %v", it.Err())
			}

			if k, _ := it.Next(); k != nil || it.Err() != nil {
				t.Fatalf("expected clean exhaustion: %v", it.Err())
			}
			if !bytes.Equal(previous, tt.value) || !bytes.Equal(key, wantKey) || !bytes.Equal(value, wantValue) {
				t.Fatal("retained read results changed after commit, close, or cursor advancement")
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
			for k, v := it.Next(); k != nil; k, v = it.Next() {
				got = append(got, string(k))
				if wantVal := "val:" + string(k); string(v) != wantVal {
					t.Fatalf("value = %q, want %q", v, wantVal)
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

func Test_Cursor_Seek(t *testing.T) {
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
			var k, v = it.Seek(seekKey)
			if k == nil {
				t.Fatalf("Seek(%q) returned nil, err=%v", seekKey, it.Err())
			}

			if !bytes.Equal(k, keys[idx]) || !bytes.Equal(v, vals[idx]) {
				t.Fatalf("Seek(%q) views = (%q, len=%d), want (%q, len=%d)",
					seekKey, k, len(v), keys[idx], len(vals[idx]))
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
		for k, _ := it.Seek(keys[195]); k != nil; k, _ = it.Next() {
			collected = append(collected, string(k))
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

		if k, _ := it.Seek(keys[10]); k == nil {
			t.Fatalf("initial Seek failed: %v", it.Err())
		}

		if k, _ := it.Seek([]byte("z")); k != nil {
			t.Fatalf("Seek past last key returned non-nil: %q", k)
		}

		if k, _ := it.Next(); k != nil || it.Err() != nil {
			t.Fatalf("Next after Seek past last key: k=%q or err=%v", k, it.Err())
		}
	})

	t.Run("respects end bound", func(t *testing.T) {
		var it, err = s.Scan(keys[5], keys[20])
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = it.Close() })

		if k, _ := it.Seek(keys[10]); k == nil || !bytes.Equal(k, keys[10]) {
			t.Fatalf("Seek inside range failed: err=%v", it.Err())
		}

		// Seeking >= end must return (nil, nil) and leave subsequent Next() returning (nil, nil).
		if k, _ := it.Seek(keys[20]); k != nil {
			t.Fatalf("Seek at end bound returned non-nil: %q", k)
		}

		if k, _ := it.Next(); k != nil || it.Err() != nil {
			t.Fatalf("Next after Seek >= end returned %q or err=%v", k, it.Err())
		}
	})

	t.Run("between key landing at or past end", func(t *testing.T) {
		var it, err = s.Scan(nil, []byte("k/0019"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = it.Close() })

		// k/0018 < k/0019 < k/0020; seeking to k/0018b (< end) lands on k/0020 (>= end).
		if k, _ := it.Seek([]byte("k/0018b")); k != nil {
			t.Fatalf("Seek landing >= end returned non-nil: %q", k)
		}

		if k, _ := it.Next(); k != nil || it.Err() != nil {
			t.Fatalf("Next after Seek landing >= end returned %q or err=%v", k, it.Err())
		}
	})

	t.Run("closed cursor", func(t *testing.T) {
		var it, err = s.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		if err = it.Close(); err != nil {
			t.Fatal(err)
		}

		if k, _ := it.Seek(keys[0]); k != nil || it.Err() != nil {
			t.Fatalf("Seek on closed cursor returned %q or err=%v", k, it.Err())
		}
	})

	t.Run("empty store", func(t *testing.T) {
		var emptyStore = openTestStore(t, t.TempDir())
		var it, err = emptyStore.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = it.Close() })

		var k1, _ = it.Seek([]byte("a"))
		var k2, _ = it.Next()
		if k1 != nil || k2 != nil || it.Err() != nil {
			t.Fatalf("Seek on empty store returned non-nil or err=%v", it.Err())
		}
	})
}

func Test_Cursor_SeekZeroAlloc(t *testing.T) {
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
	var warm *Cursor
	if warm, err = s.Scan(nil, nil); err != nil {
		t.Fatal(err)
	}
	for k, v := warm.Next(); k != nil; k, v = warm.Next() {
		_ = k
		_ = v
	}

	if err = errors.Join(warm.Err(), warm.Close()); err != nil {
		t.Fatal(err)
	}

	var it *Cursor
	if it, err = s.Scan(nil, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := it.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	// Warm tree iterator stack and it.scratch on both inline and external entries.
	if k1, _ := it.Seek(keys[10]); k1 == nil {
		t.Fatalf("warmup Seek failed: %v", it.Err())
	}

	if k2, _ := it.Seek(keys[201]); k2 == nil {
		t.Fatalf("warmup Seek failed: %v", it.Err())
	}

	var total int
	var allocs = testing.AllocsPerRun(100, func() {
		var k, v = it.Seek(keys[12])
		if k == nil {
			t.Fatalf("Seek inline failed: %v", it.Err())
		}

		total += len(k) + len(v)

		if k, v = it.Seek(keys[211]); k == nil {
			t.Fatalf("Seek external failed: %v", it.Err())
		}

		total += len(k) + len(v)

		if k, v = it.Seek(keys[44]); k == nil {
			t.Fatalf("Seek backward inline failed: %v", it.Err())
		}

		total += len(k) + len(v)

		if k, v = it.Seek(keys[133]); k == nil {
			t.Fatalf("Seek forward external failed: %v", it.Err())
		}

		total += len(k) + len(v)
	})
	if total == 0 {
		t.Fatal("expected non-zero bytes read")
	}
	if allocs != 0 {
		t.Fatalf("Cursor.Seek + KeyView + ValueView allocated %.2f allocs/op, want 0", allocs)
	}
}

func Test_Cursor_LastAndPrev(t *testing.T) {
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
				for k, _ := it.Last(); k != nil; k, _ = it.Prev() {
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
				for k, v := it.Last(); k != nil; k, v = it.Prev() {
					got = append(got, string(k))
					if wantVal := "val:" + string(k); string(v) != wantVal {
						t.Fatalf("value = %q, want %q", v, wantVal)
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
		if k, _ := it.Last(); k != nil || it.Err() != nil || it.Key() != nil || it.Value() != nil {
			t.Fatalf("empty Last() = %q or err=%v", k, it.Err())
		}

		if k, _ := it.Prev(); k != nil || it.Err() != nil {
			t.Fatalf("empty Prev() after Last() = %q or err=%v", k, it.Err())
		}

		if it, err = empty.Scan(nil, nil); err != nil {
			t.Fatal(err)
		}

		if k, _ := it.Prev(); k != nil || it.Err() != nil {
			t.Fatalf("Prev() before positioning on empty store = %q or err=%v", k, it.Err())
		}

		var single = openTestStore(t, t.TempDir())
		if err = single.Put([]byte("only"), []byte("val")); err != nil {
			t.Fatal(err)
		}

		// Prev before positioning returns (nil, nil) and releases snapshot.
		if it, err = single.Scan(nil, nil); err != nil {
			t.Fatal(err)
		}

		var g = it.generation
		if k, _ := it.Prev(); k != nil || it.Err() != nil {
			t.Fatalf("Prev() before positioning = %q or err=%v", k, it.Err())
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

		if k, _ := it.Last(); k == nil || string(it.Key()) != "only" || string(it.Value()) != "val" {
			t.Fatalf("Last() on single entry = (%q, %q, %v)", it.Key(), it.Value(), it.Err())
		}

		if k, _ := it.Prev(); k != nil || it.Err() != nil || g.refCount() != 0 || !g.closed.Load() {
			t.Fatalf("Prev() exhaustion did not release generation: err=%v refs=%d closed=%t", it.Err(), g.refCount(), g.closed.Load())
		}
	})

	t.Run("closed cursor and unmarshal checksum", func(t *testing.T) {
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

		var it *Cursor
		if it, err = s.Scan(nil, nil); err != nil {
			t.Fatal(err)
		}

		var idx = count - 1
		for k, _ := it.Last(); k != nil; k, _ = it.Prev() {
			var got testRecord
			if decErr := it.UnmarshalValue(&got); decErr != nil || !got.equal(recs[idx]) {
				t.Fatalf("UnmarshalValue(%d) = (%+v, %v), want %+v", idx, got, decErr, recs[idx])
			}

			if !bytes.Equal(k, keys[idx]) {
				t.Fatalf("KeyView(%d) = %q, want %q", idx, k, keys[idx])
			}

			idx--
		}

		if idx != -1 || it.Err() != nil {
			t.Fatalf("reverse scan ended at idx=%d, err=%v", idx, it.Err())
		}

		var lk, _ = it.Last()
		var pk, _ = it.Prev()
		if lk != nil || pk != nil || it.Err() != nil {
			t.Fatalf("exhausted cursor returned non-nil or err=%v", it.Err())
		}

		if it, err = s.Scan(nil, nil); err != nil {
			t.Fatal(err)
		}

		if err = it.Close(); err != nil {
			t.Fatal(err)
		}

		lk, _ = it.Last()
		pk, _ = it.Prev()
		if lk != nil || pk != nil || it.Err() != nil {
			t.Fatalf("closed cursor returned non-nil or err=%v", it.Err())
		}
	})
}

func Test_Cursor_DirectionSwitching(t *testing.T) {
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

	var assertEntry = func(t *testing.T, it *Cursor, idx int) {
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

		if k, _ := it.Next(); k == nil {
			t.Fatalf("first Next failed: %v", it.Err())
		}

		assertEntry(t, it, 10)
		if k, _ := it.Next(); k == nil {
			t.Fatalf("second Next failed: %v", it.Err())
		}

		assertEntry(t, it, 11)
		if k, _ := it.Prev(); k == nil {
			t.Fatalf("Prev from 11 failed: %v", it.Err())
		}

		assertEntry(t, it, 10)
		if k, _ := it.Next(); k == nil {
			t.Fatalf("Next from 10 failed: %v", it.Err())
		}

		assertEntry(t, it, 11)

		// Seek to gap between keys[99] and keys[100], then Prev -> Next.
		if k, _ := it.Seek([]byte("k/0199")); k == nil {
			t.Fatalf("Seek gap failed: %v", it.Err())
		}

		assertEntry(t, it, 100)
		if k, _ := it.Prev(); k == nil {
			t.Fatalf("Prev after Seek failed: %v", it.Err())
		}

		assertEntry(t, it, 99)
		if k, _ := it.Next(); k == nil {
			t.Fatalf("Next after Prev failed: %v", it.Err())
		}

		assertEntry(t, it, 100)

		// Seek below start clamps to start (keys[10]).
		if k, _ := it.Seek(keys[2]); k == nil {
			t.Fatalf("Seek below start failed: %v", it.Err())
		}

		assertEntry(t, it, 10)

		// Last -> Prev -> Next stays below end bound (keys[190]).
		if k, _ := it.Last(); k == nil {
			t.Fatalf("Last failed: %v", it.Err())
		}

		assertEntry(t, it, 189)
		if k, _ := it.Prev(); k == nil {
			t.Fatalf("Prev from Last failed: %v", it.Err())
		}

		assertEntry(t, it, 188)
		if k, _ := it.Next(); k == nil {
			t.Fatalf("Next from 188 failed: %v", it.Err())
		}

		assertEntry(t, it, 189)

		// Next past end bound exhausts cleanly.
		if k, _ := it.Next(); k != nil || it.Err() != nil {
			t.Fatalf("Next past end = %q or err=%v", k, it.Err())
		}
	})

	t.Run("Prev off start bound exhausts cleanly", func(t *testing.T) {
		var it, scanErr = s.Scan(keys[10], keys[20])
		if scanErr != nil {
			t.Fatal(scanErr)
		}
		t.Cleanup(func() { _ = it.Close() })

		if k, _ := it.Next(); k == nil {
			t.Fatalf("Next failed: %v", it.Err())
		}

		assertEntry(t, it, 10)
		if k, _ := it.Prev(); k != nil || it.Err() != nil {
			t.Fatalf("Prev before start bound = %q or err=%v", k, it.Err())
		}
	})

	t.Run("zero-alloc Last and Prev", func(t *testing.T) {
		var it, scanErr = s.Scan(nil, nil)
		if scanErr != nil {
			t.Fatal(scanErr)
		}
		t.Cleanup(func() { _ = it.Close() })

		// Warm tree iterator stack and scratch for inline and external entries.
		if k, _ := it.Last(); k == nil {
			t.Fatalf("warmup Last failed: %v", it.Err())
		}

		if k, _ := it.Prev(); k == nil {
			t.Fatalf("warmup Prev 1 failed: %v", it.Err())
		}

		if k, _ := it.Prev(); k == nil {
			t.Fatalf("warmup Prev 2 failed: %v", it.Err())
		}

		var total int
		var allocs = testing.AllocsPerRun(100, func() {
			var k, v = it.Last()
			if k == nil {
				t.Fatalf("Last failed: %v", it.Err())
			}

			total += len(k) + len(v)

			if k, v = it.Prev(); k == nil {
				t.Fatalf("Prev inline failed: %v", it.Err())
			}

			total += len(k) + len(v)

			if k, v = it.Prev(); k == nil {
				t.Fatalf("Prev external failed: %v", it.Err())
			}

			total += len(k) + len(v)

			if k, v = it.Next(); k == nil {
				t.Fatalf("Next after Prev failed: %v", it.Err())
			}

			total += len(k) + len(v)
		})
		if total == 0 {
			t.Fatal("expected non-zero bytes read")
		}
		if allocs != 0 {
			t.Fatalf("Cursor.Last/Prev/Next allocated %.2f allocs/op, want 0", allocs)
		}
	})
}

func Test_Cursor_BoundsAndPrefixIsolation(t *testing.T) {
	var s = openTestStore(t, t.TempDir())
	var seed = []string{"", "a", "aa", "ab", "b", "c", "\x01\xff", "\x01\xff\x00", "\x02", "\xff", "\xff\xff", "\xff\xff\x01"}

	// Seed root, parent bucket, target bucket, sibling bucket, and nested sub-bucket.
	for _, k := range seed {
		var kb = []byte(k)
		if err := s.Put(kb, []byte("root:"+k)); err != nil {
			t.Fatal(err)
		}
		if err := s.Bucket("app").Put(kb, []byte("parent:"+k)); err != nil {
			t.Fatal(err)
		}
		if err := s.Bucket("app", "users").Put(kb, []byte("bucket:"+k)); err != nil {
			t.Fatal(err)
		}
		if err := s.Bucket("app", "users", "meta").Put(kb, []byte("child:"+k)); err != nil {
			t.Fatal(err)
		}
		if err := s.Bucket("app", "users2").Put(kb, []byte("sibling:"+k)); err != nil {
			t.Fatal(err)
		}
	}

	type rangeCase struct {
		name  string
		start []byte
		end   []byte
		want  []string
	}

	var rangeTests = []rangeCase{
		{name: "unbounded nil", want: []string{"", "\x01\xff", "\x01\xff\x00", "\x02", "a", "aa", "ab", "b", "c", "\xff", "\xff\xff", "\xff\xff\x01"}},
		{name: "empty bounds", start: []byte{}, end: []byte{}},
		{name: "half open", start: []byte("a"), end: []byte("b"), want: []string{"a", "aa", "ab"}},
		{name: "equal bounds empty", start: []byte("a"), end: []byte("a")},
		{name: "reversed bounds empty", start: []byte("c"), end: []byte("a")},
	}

	type prefixCase struct {
		name   string
		prefix []byte
		want   []string
	}

	var prefixTests = []prefixCase{
		{name: "trailing 0xff rollover", prefix: []byte{0x01, 0xff}, want: []string{"\x01\xff", "\x01\xff\x00"}},
		{name: "single 0xff rollover", prefix: []byte{0xff}, want: []string{"\xff", "\xff\xff", "\xff\xff\x01"}},
		{name: "all 0xff rollover", prefix: []byte{0xff, 0xff}, want: []string{"\xff\xff", "\xff\xff\x01"}},
	}

	var verifyRange = func(t *testing.T, label, valPrefix string, openFn func(start, end []byte) (*Cursor, error)) {
		t.Helper()
		for _, tt := range rangeTests {
			t.Run(label+"/"+tt.name, func(t *testing.T) {
				var c, err = openFn(tt.start, tt.end)
				if err != nil {
					t.Fatal(err)
				}

				var got []string
				for k, v := c.Next(); k != nil; k, v = c.Next() {
					got = append(got, string(k))
					if wantVal := valPrefix + string(k); string(v) != wantVal {
						t.Fatalf("value = %q, want %q (isolation leak)", v, wantVal)
					}
				}

				if err = errors.Join(c.Err(), c.Close()); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(got, tt.want) {
					t.Fatalf("keys = %q, want %q", got, tt.want)
				}
			})
		}
	}

	var verifyPrefix = func(t *testing.T, label, valPrefix string, openFn func(prefix []byte) (*Cursor, error)) {
		t.Helper()
		for _, tt := range prefixTests {
			t.Run(label+"/"+tt.name, func(t *testing.T) {
				var c, err = openFn(tt.prefix)
				if err != nil {
					t.Fatal(err)
				}

				var got []string
				for k, v := c.Next(); k != nil; k, v = c.Next() {
					got = append(got, string(k))
					if wantVal := valPrefix + string(k); string(v) != wantVal {
						t.Fatalf("value = %q, want %q (isolation leak)", v, wantVal)
					}
				}

				if err = errors.Join(c.Err(), c.Close()); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(got, tt.want) {
					t.Fatalf("keys = %q, want %q", got, tt.want)
				}
			})
		}
	}

	var b = s.Bucket("app", "users")
	verifyRange(t, "Store", "root:", s.Scan)
	verifyPrefix(t, "StorePrefix", "root:", s.ScanPrefix)
	verifyRange(t, "Bucket", "bucket:", b.Scan)
	verifyPrefix(t, "BucketPrefix", "bucket:", b.ScanPrefix)

	if err := s.Update(func(tx *Tx) error {
		var tb = tx.Bucket("app", "users")
		verifyRange(t, "Tx", "root:", tx.Scan)
		verifyPrefix(t, "TxPrefix", "root:", tx.ScanPrefix)
		verifyRange(t, "TxBucket", "bucket:", tb.Scan)
		verifyPrefix(t, "TxBucketPrefix", "bucket:", tb.ScanPrefix)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func Test_Cursor_SeekClampingAndReSeek(t *testing.T) {
	var s = openTestStore(t, t.TempDir())
	for _, k := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		if err := s.Put([]byte(k), []byte("base-"+k)); err != nil {
			t.Fatal(err)
		}
		if err := s.Bucket("bkt").Put([]byte(k), []byte("bkt-"+k)); err != nil {
			t.Fatal(err)
		}
	}

	var runClampingChecks = func(t *testing.T, openFn func(start, end []byte) (*Cursor, error), valPrefix string) {
		t.Helper()
		var c, err = openFn([]byte("c"), []byte("f"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })

		// Forward seek inside [c, f).
		if k, v := c.Seek([]byte("d")); k == nil || string(k) != "d" || string(v) != valPrefix+"d" {
			t.Fatalf("Seek(d) = (%q, %q, %v)", k, v, c.Err())
		}

		// Interleaved Next.
		if k, _ := c.Next(); k == nil || string(k) != "e" {
			t.Fatalf("Next after Seek(d) = (%q, %v)", k, c.Err())
		}

		// Backward seek below start must clamp strictly to start ("c").
		if k, _ := c.Seek([]byte("a")); k == nil || string(k) != "c" {
			t.Fatalf("Seek(a) clamp = (%q, %v), want c", k, c.Err())
		}

		if k, _ := c.Seek(nil); k == nil || string(k) != "c" {
			t.Fatalf("Seek(nil) clamp = (%q, %v), want c", k, c.Err())
		}

		// Seek at end bound returns immediate EOF without leaking "f".
		if k, _ := c.Seek([]byte("f")); k != nil || c.Err() != nil || c.KeyView() != nil {
			t.Fatalf("Seek(end) = key:%q err:%v, want EOF", k, c.Err())
		}

		// Seek past end bound also returns immediate EOF.
		var c2 *Cursor
		if c2, err = openFn([]byte("c"), []byte("f")); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c2.Close() })

		if k, _ := c2.Seek([]byte("z")); k != nil || c2.Err() != nil || c2.KeyView() != nil {
			t.Fatalf("Seek(past end) = key:%q err:%v, want EOF", k, c2.Err())
		}
	}

	t.Run("Store", func(t *testing.T) {
		runClampingChecks(t, s.Scan, "base-")
	})
	t.Run("Bucket", func(t *testing.T) {
		runClampingChecks(t, s.Bucket("bkt").Scan, "bkt-")
	})

	t.Run("Tx and TxBucket RYOW tombstones and re-seek", func(t *testing.T) {
		if err := s.Update(func(tx *Tx) error {
			// Apply identical RYOW mutations to root Tx and TxBucket("bkt"):
			// delete "c" and "e", overwrite "d", add "dd" (middle) and "z" (past last base key).
			var mutate = func(put func([]byte, []byte) error, del func([]byte) error) error {
				if err := del([]byte("c")); err != nil {
					return err
				}
				if err := del([]byte("e")); err != nil {
					return err
				}
				if err := put([]byte("d"), []byte("ov-d")); err != nil {
					return err
				}
				if err := put([]byte("dd"), []byte("ov-dd")); err != nil {
					return err
				}
				return put([]byte("z"), []byte("ov-z"))
			}

			if err := mutate(tx.Put, tx.Delete); err != nil {
				return err
			}
			var tb = tx.Bucket("bkt")
			if err := mutate(tb.Put, tb.Delete); err != nil {
				return err
			}

			var verifyRYOW = func(label string, scan func([]byte, []byte) (*Cursor, error), basePrefix string) error {
				var c, err = scan([]byte("b"), []byte("z1"))
				if err != nil {
					return fmt.Errorf("%s: scan: %w", label, err)
				}
				defer func() { _ = c.Close() }()

				// Seek directly onto deleted tombstone "c" skips to overwritten "d".
				if k, v := c.Seek([]byte("c")); k == nil || string(k) != "d" || string(v) != "ov-d" {
					return fmt.Errorf("%s: Seek(tombstone c) = (%q, %q, %v)", label, k, v, c.Err())
				}

				// Next advances to overlay-only "dd".
				if k, v := c.Next(); k == nil || string(k) != "dd" || string(v) != "ov-dd" {
					return fmt.Errorf("%s: Next after d = (%q, %q, %v)", label, k, v, c.Err())
				}

				// Seek onto deleted tombstone "e" skips to base "f".
				if k, v := c.Seek([]byte("e")); k == nil || string(k) != "f" || string(v) != basePrefix+"f" {
					return fmt.Errorf("%s: Seek(tombstone e) = (%q, %q, %v)", label, k, v, c.Err())
				}

				// Backward re-seek below start clamps to start ("b").
				if k, v := c.Seek([]byte("a")); k == nil || string(k) != "b" || string(v) != basePrefix+"b" {
					return fmt.Errorf("%s: Seek(below start) = (%q, %q, %v)", label, k, v, c.Err())
				}

				// Last -> Prev onto base "g" -> Next reverses to forward, exhausting base and returning overlay "z".
				if k, _ := c.Last(); k == nil || string(k) != "z" {
					return fmt.Errorf("%s: Last() = (%q, %v)", label, k, c.Err())
				}

				if k, _ := c.Prev(); k == nil || string(k) != "g" {
					return fmt.Errorf("%s: Prev() from z = (%q, %v)", label, k, c.Err())
				}

				if k, v := c.Next(); k == nil || string(k) != "z" || string(v) != "ov-z" {
					return fmt.Errorf("%s: Next() reversing into tail overlay z = (%q, %q, %v)", label, k, v, c.Err())
				}

				// Seek at end returns immediate EOF.
				if k, _ := c.Seek([]byte("z1")); k != nil || c.Err() != nil {
					return fmt.Errorf("%s: Seek(end) returned %q or err=%v", label, k, c.Err())
				}

				return nil
			}

			if err := verifyRYOW("Tx", tx.Scan, "base-"); err != nil {
				return err
			}

			return verifyRYOW("TxBucket", tb.Scan, "bkt-")
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func Test_Cursor_ViewsCopiesAndUnmarshal(t *testing.T) {
	t.Run("views and owned copies across storage tiers", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		var entries = buildViewTestEntries(t, s)

		var c, err = s.Scan(nil, []byte("g"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })

		for _, want := range entries {
			var kv, vv = c.Next()
			if kv == nil {
				t.Fatalf("%s: Next() = nil, err=%v", want.name, c.Err())
			}

			if !bytes.Equal(kv, want.key) || !bytes.Equal(vv, want.value) {
				t.Fatalf("%s: view mismatch got (%q, len=%d), want (%q, len=%d)",
					want.name, kv, len(vv), want.key, len(want.value))
			}

			var k, v = c.Key(), c.Value()
			if cap(k) != len(k) || cap(v) != len(v) {
				t.Fatalf("%s: caps = (%d, %d), want (%d, %d)", want.name, cap(k), cap(v), len(k), len(v))
			}

			var kExt, vExt = append(k, 0xaa), append(v, 0xbb)
			if !bytes.Equal(k, want.key) || !bytes.Equal(v, want.value) || kExt[len(k)] != 0xaa || vExt[len(v)] != 0xbb {
				t.Fatalf("%s: append mutated sibling owned slice", want.name)
			}
		}

		if k, _ := c.Next(); k != nil || c.Err() != nil {
			t.Fatalf("expected clean exhaustion, err=%v", c.Err())
		}
	})

	t.Run("UnmarshalValue error and valid paths", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		var rec = testRecord{ID: 7, Name: "seven", Active: true, Payload: []byte("ok")}
		if err := s.PutValue([]byte("a-good"), &rec); err != nil {
			t.Fatal(err)
		}
		if err := s.Put([]byte("b-corrupt"), []byte{0xff, 0xff, 0xff}); err != nil {
			t.Fatal(err)
		}

		// Nil cursor returns ErrNotFound.
		var nilCursor *Cursor
		var dst testRecord
		if err := nilCursor.UnmarshalValue(&dst); !errors.Is(err, ErrNotFound) {
			t.Fatalf("nil Cursor.UnmarshalValue = %v, want ErrNotFound", err)
		}

		var c, err = s.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })

		// Nil dst returns ErrNilValue.
		if err = c.UnmarshalValue(nil); !errors.Is(err, ErrNilValue) {
			t.Fatalf("UnmarshalValue(nil) = %v, want ErrNilValue", err)
		}
		// Unpositioned cursor returns ErrNotFound.
		if err = c.UnmarshalValue(&dst); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unpositioned UnmarshalValue = %v, want ErrNotFound", err)
		}

		// Valid entry decodes cleanly.
		if k, _ := c.Next(); k == nil {
			t.Fatalf("Next(good) failed: %v", c.Err())
		}

		if err = c.UnmarshalValue(&dst); err != nil || !dst.equal(rec) {
			t.Fatalf("UnmarshalValue(good) = (%+v, %v), want %+v", dst, err, rec)
		}

		// Corrupt payload returns decode error.
		if k, _ := c.Next(); k == nil {
			t.Fatalf("Next(corrupt) failed: %v", c.Err())
		}

		if err = c.UnmarshalValue(&dst); err == nil {
			t.Fatal("UnmarshalValue(corrupt) = nil, want decode error")
		}

		// Exhausted cursor returns ErrNotFound.
		if k, _ := c.Next(); k != nil {
			t.Fatal("expected exhaustion")
		}
		if err = c.UnmarshalValue(&dst); !errors.Is(err, ErrNotFound) {
			t.Fatalf("exhausted UnmarshalValue = %v, want ErrNotFound", err)
		}

		// Cursor with stored error surfaces c.Err().
		var errCursor = &Cursor{err: ErrClosed}
		if err = errCursor.UnmarshalValue(&dst); !errors.Is(err, ErrClosed) {
			t.Fatalf("error Cursor.UnmarshalValue = %v, want ErrClosed", err)
		}
	})
}

func Test_Cursor_LifecycleAndConcurrency(t *testing.T) {
	t.Run("double close and post-close methods", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		if err := s.Put([]byte("k1"), []byte("v1")); err != nil {
			t.Fatal(err)
		}

		var c, err = s.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		var g = c.generation
		if err = c.Close(); err != nil {
			t.Fatalf("first Close() = %v", err)
		}
		if err = c.Close(); err != nil {
			t.Fatalf("second Close() = %v", err)
		}
		if refs := g.refCount(); refs != 1 {
			t.Fatalf("generation refs after double Close = %d, want 1", refs)
		}

		var dst testRecord
		var nk, _ = c.Next()
		var pk, _ = c.Prev()
		var sk, _ = c.Seek([]byte("k1"))
		var lk, _ = c.Last()
		if nk != nil || pk != nil || sk != nil || lk != nil {
			t.Fatal("closed cursor navigation method returned non-nil")
		}
		if c.Key() != nil || c.Value() != nil || c.KeyView() != nil || c.ValueView() != nil || c.Err() != nil {
			t.Fatalf("closed cursor retained state: err=%v", c.Err())
		}
		if err = c.UnmarshalValue(&dst); !errors.Is(err, ErrNotFound) {
			t.Fatalf("closed UnmarshalValue = %v, want ErrNotFound", err)
		}
	})

	t.Run("open cursor survives concurrent Put Compact and Store.Close", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		const count = 48
		for i := range count {
			var k = []byte(fmt.Sprintf("item-%03d", i))
			var v = bytes.Repeat([]byte{byte(i)}, valuelog.InlineLimit+16)
			if err := s.Put(k, v); err != nil {
				t.Fatal(err)
			}
		}

		var c, err = s.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })

		var g = c.generation
		if k, _ := c.Next(); k == nil || string(k) != "item-000" {
			t.Fatalf("initial Next = (%q, %v)", k, c.Err())
		}

		// Concurrent Put + Compact while cursor holds old generation.
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range count {
				_ = s.Put([]byte(fmt.Sprintf("item-%03d", i)), []byte("mutated"))
			}
		}()

		if err = s.Compact(); err != nil {
			t.Fatalf("Compact with open cursor = %v", err)
		}
		wg.Wait()

		// Close store while cursor is still open.
		if err = s.Close(); err != nil {
			t.Fatalf("Store.Close with open cursor = %v", err)
		}

		// Cursor finishes reading its original snapshot cleanly and releases old generation.
		for i := 1; i < count; i++ {
			var wantK = fmt.Sprintf("item-%03d", i)
			var wantV = bytes.Repeat([]byte{byte(i)}, valuelog.InlineLimit+16)
			if k, v := c.Next(); k == nil || string(k) != wantK || !bytes.Equal(v, wantV) {
				t.Fatalf("post-compact/close entry %d = (%q, len=%d, %v)", i, k, len(v), c.Err())
			}
		}

		if k, _ := c.Next(); k != nil || c.Err() != nil {
			t.Fatalf("expected clean exhaustion, err=%v", c.Err())
		}
		if g.refCount() != 0 || !g.closed.Load() {
			t.Fatalf("old generation not released: refs=%d closed=%t", g.refCount(), g.closed.Load())
		}
	})
}

func Test_Cursor_ErrorPaths(t *testing.T) {
	var makeMultiLeafStore = func(t *testing.T) *Store {
		t.Helper()
		var s = openTestStore(t, t.TempDir())
		var b = NewBatch()
		for i := range 200 {
			b.Put([]byte(fmt.Sprintf("k/%04d", i)), bytes.Repeat([]byte{'v'}, 48))
		}

		if err := s.Apply(b); err != nil {
			t.Fatal(err)
		}
		return s
	}

	t.Run("Last with nil end uses SeekLast", func(t *testing.T) {
		var s = makeMultiLeafStore(t)
		var c, err = s.scanRaw(nil, nil, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })

		var k, _ = c.Last()
		if k == nil {
			t.Fatalf("scanRaw Last() = nil, err=%v", c.Err())
		}

		if !bytes.HasSuffix(k, []byte("k/0199")) {
			t.Fatalf("scanRaw Last() key = %q, want suffix k/0199", k)
		}
	})

	t.Run("newCursor and newTxCursor MakeIterator failure", func(t *testing.T) {
		var s = makeMultiLeafStore(t)
		var g = s.live.Load().generation
		var origRead = g.read
		var wantErr = errors.New("injected scan open read error")

		g.read = func(uint64) (*disk.Page, error) {
			return nil, wantErr
		}
		defer func() { g.read = origRead }()

		if _, err := s.Scan(nil, nil); !errors.Is(err, wantErr) {
			t.Fatalf("Store.Scan error = %v, want %v", err, wantErr)
		}
		if refs := g.refCount(); refs != 1 {
			t.Fatalf("generation refs after failed Scan = %d, want 1", refs)
		}

		if err := s.View(func(tx *Tx) error {
			if _, scanErr := tx.Scan(nil, nil); !errors.Is(scanErr, wantErr) {
				return fmt.Errorf("Tx.Scan error = %v, want %v", scanErr, wantErr)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("Seek Last and direction reversal read errors", func(t *testing.T) {
		var wantErr = errors.New("injected cursor read error")

		t.Run("Seek error", func(t *testing.T) {
			var s = makeMultiLeafStore(t)
			var g = s.live.Load().generation
			var origRead = g.read
			var failReads bool
			g.read = func(offset uint64) (*disk.Page, error) {
				if failReads {
					return nil, wantErr
				}
				return origRead(offset)
			}
			defer func() { g.read = origRead }()

			var c, err = s.Scan(nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })

			failReads = true
			if k, _ := c.Seek([]byte("k/0100")); k != nil || !errors.Is(c.Err(), wantErr) {
				t.Fatalf("Seek error = %v, want %v", c.Err(), wantErr)
			}
		})

		t.Run("Last error", func(t *testing.T) {
			var s = makeMultiLeafStore(t)
			var g = s.live.Load().generation
			var origRead = g.read
			var failReads bool
			g.read = func(offset uint64) (*disk.Page, error) {
				if failReads {
					return nil, wantErr
				}
				return origRead(offset)
			}
			defer func() { g.read = origRead }()

			var c, err = s.Scan(nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })

			failReads = true
			if k, _ := c.Last(); k != nil || !errors.Is(c.Err(), wantErr) {
				t.Fatalf("Last error = %v, want %v", c.Err(), wantErr)
			}
		})

		t.Run("merged loadBase loadBasePrev and direction reversal errors", func(t *testing.T) {
			var s = makeMultiLeafStore(t)
			var g = s.live.Load().generation
			var origRead = g.read
			var failReads bool
			g.read = func(offset uint64) (*disk.Page, error) {
				if failReads {
					return nil, wantErr
				}
				return origRead(offset)
			}
			defer func() { g.read = origRead }()

			if err := s.Update(func(tx *Tx) error {
				if putErr := tx.Put([]byte("k/0000a"), []byte("ov-start")); putErr != nil {
					return putErr
				}
				if putErr := tx.Put([]byte("k/0199a"), []byte("ov-end")); putErr != nil {
					return putErr
				}

				// 1. nextMerged -> loadBase error.
				var mc1, scanErr = tx.Scan(nil, nil)
				if scanErr != nil {
					return scanErr
				}
				defer func() { _ = mc1.Close() }()

				for k, _ := mc1.Next(); k != nil; k, _ = mc1.Next() {
					if string(k) == "k/0010" {
						break
					}
				}

				failReads = true
				for k, _ := mc1.Next(); k != nil; k, _ = mc1.Next() {
				}

				failReads = false
				if !errors.Is(mc1.Err(), wantErr) {
					return fmt.Errorf("nextMerged/loadBase error = %v, want %v", mc1.Err(), wantErr)
				}

				// 2. prevMerged -> loadBasePrev error.
				var mc2 *Cursor
				if mc2, scanErr = tx.Scan(nil, nil); scanErr != nil {
					return scanErr
				}
				defer func() { _ = mc2.Close() }()

				if k, _ := mc2.Last(); k == nil {
					return fmt.Errorf("mc2 Last failed: %v", mc2.Err())
				}

				failReads = true
				for k, _ := mc2.Prev(); k != nil; k, _ = mc2.Prev() {
				}

				failReads = false
				if !errors.Is(mc2.Err(), wantErr) {
					return fmt.Errorf("prevMerged/loadBasePrev error = %v, want %v", mc2.Err(), wantErr)
				}

				// 3. merged reverseToForward error.
				var mc3 *Cursor
				if mc3, scanErr = tx.Scan(nil, nil); scanErr != nil {
					return scanErr
				}
				defer func() { _ = mc3.Close() }()

				if err := mc3.iter.Seek(mc3.root, nil); err != nil {
					return err
				}

				mc3.dir = iterDirBackward
				mc3.keyView = []byte("k/0199a")
				failReads = true
				if k, _ := mc3.Next(); k != nil || !errors.Is(mc3.Err(), wantErr) {
					failReads = false
					return fmt.Errorf("merged reverseToForward error = %v, want %v", mc3.Err(), wantErr)
				}

				failReads = false

				// 4. merged reverseToBackward error.
				var mc4 *Cursor
				if mc4, scanErr = tx.Scan(nil, nil); scanErr != nil {
					return scanErr
				}
				defer func() { _ = mc4.Close() }()

				if k, _ := mc4.Next(); k == nil {
					return fmt.Errorf("mc4 Next failed: %v", mc4.Err())
				}

				if err := mc4.iter.SeekLast(mc4.root); err != nil {
					return err
				}

				mc4.dir = iterDirForward
				mc4.keyView = []byte("k/0000")
				failReads = true
				if k, _ := mc4.Prev(); k != nil || !errors.Is(mc4.Err(), wantErr) {
					failReads = false
					return fmt.Errorf("merged reverseToBackward error = %v, want %v", mc4.Err(), wantErr)
				}

				failReads = false
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	})
}

func Test_Cursor_FirstAndTxRepositionAfterEOF(t *testing.T) {
	var s = openTestStore(t, t.TempDir())
	for _, k := range []string{"a", "b", "c", "d"} {
		if err := s.Put([]byte(k), []byte("root-"+k)); err != nil {
			t.Fatal(err)
		}

		if err := s.Bucket("items").Put([]byte(k), []byte("bkt-"+k)); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("First on Store and Bucket", func(t *testing.T) {
		var c, err = s.Scan([]byte("b"), []byte("d"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()

		if k, _ := c.Last(); k == nil || string(k) != "c" {
			t.Fatalf("Last() = (%q, %v), want c", k, c.Err())
		}

		if k, _ := c.First(); k == nil || string(k) != "b" {
			t.Fatalf("First() = (%q, %v), want b", k, c.Err())
		}

		// Standalone cursor still closes on exhaustion.
		if k, _ := c.Seek([]byte("z")); k != nil {
			t.Fatalf("Seek(z) = %q, want nil", k)
		}

		if k, _ := c.First(); k != nil {
			t.Fatalf("standalone First() after EOF = %q, want nil", k)
		}
	})

	t.Run("First zero alloc", func(t *testing.T) {
		var c, err = s.Bucket("items").Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()

		var total int
		var allocs = testing.AllocsPerRun(50, func() {
			var k, v = c.First()
			if k == nil {
				t.Fatalf("First() failed: %v", c.Err())
			}

			total += len(k) + len(v)
		})
		if total == 0 {
			t.Fatal("expected non-zero bytes read")
		}

		if allocs != 0 {
			t.Fatalf("Cursor.First allocated %.2f allocs/op, want 0", allocs)
		}
	})

	t.Run("Tx View cursor repositions after EOF and BOF", func(t *testing.T) {
		var leaked *Cursor
		if err := s.View(func(tx *Tx) error {
			var c, err = tx.Bucket("items").Scan(nil, nil)
			if err != nil {
				return err
			}

			leaked = c

			// Seek past end -> EOF, then reposition with Last and walk Prev to BOF.
			if k, _ := c.Seek([]byte("zzz")); k != nil || c.Err() != nil {
				return fmt.Errorf("Seek(zzz) = %q or err=%v", k, c.Err())
			}

			var nk, _ = c.Next()
			var pk, _ = c.Prev()
			if nk != nil || pk != nil {
				return fmt.Errorf("Next/Prev after EOF should stay nil")
			}

			var lastK, _ = c.Last()
			if lastK == nil || string(lastK) != "d" {
				return fmt.Errorf("Last() after EOF = (%q, %v), want d", lastK, c.Err())
			}

			var back []string
			back = append(back, string(lastK))
			for k, _ := c.Prev(); k != nil; k, _ = c.Prev() {
				back = append(back, string(k))
			}

			if c.Err() != nil {
				return fmt.Errorf("Prev err = %v", c.Err())
			}

			if !slices.Equal(back, []string{"d", "c", "b", "a"}) {
				return fmt.Errorf("back = %q, want [d c b a]", back)
			}

			pk, _ = c.Prev()
			nk, _ = c.Next()
			if pk != nil || nk != nil {
				return fmt.Errorf("Prev/Next after BOF should stay nil")
			}

			// Reposition with First and walk Next to EOF.
			var firstK, _ = c.First()
			if firstK == nil || string(firstK) != "a" {
				return fmt.Errorf("First() after BOF = (%q, %v), want a", firstK, c.Err())
			}

			var fwd []string
			fwd = append(fwd, string(firstK))
			for k, _ := c.Next(); k != nil; k, _ = c.Next() {
				fwd = append(fwd, string(k))
			}

			if c.Err() != nil {
				return fmt.Errorf("Next err = %v", c.Err())
			}

			if !slices.Equal(fwd, []string{"a", "b", "c", "d"}) {
				return fmt.Errorf("fwd = %q, want [a b c d]", fwd)
			}

			// Reposition with Seek after forward EOF.
			if k, _ := c.Seek([]byte("b")); k == nil || string(k) != "b" {
				return fmt.Errorf("Seek(b) after EOF = (%q, %v), want b", k, c.Err())
			}

			// Deliberately do not call c.Close(); Tx owns the snapshot.
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// After Tx ends, cursor reports ErrTxClosed on any positioning call.
		if k, _ := leaked.First(); k != nil || !errors.Is(leaked.Err(), ErrTxClosed) {
			t.Fatalf("First after Tx end = err %v, want ErrTxClosed", leaked.Err())
		}
	})

	t.Run("Tx Update RYOW cursor repositions after EOF", func(t *testing.T) {
		if err := s.Update(func(tx *Tx) error {
			var b = tx.Bucket("items")
			if err := b.Delete([]byte("a")); err != nil {
				return err
			}

			if err := b.Put([]byte("e"), []byte("bkt-e")); err != nil {
				return err
			}

			var c, err = b.Scan(nil, nil)
			if err != nil {
				return err
			}

			if k, _ := c.Seek([]byte("zzz")); k != nil || c.Err() != nil {
				return fmt.Errorf("Seek(zzz) = %q or err=%v", k, c.Err())
			}

			if k, _ := c.Last(); k == nil || string(k) != "e" {
				return fmt.Errorf("Last() after EOF = (%q, %v), want e", k, c.Err())
			}

			if k, _ := c.First(); k == nil || string(k) != "b" {
				return fmt.Errorf("First() after Last = (%q, %v), want b", k, c.Err())
			}

			// Explicit Close still permanently closes a Tx cursor.
			if err = c.Close(); err != nil {
				return err
			}

			var fk, _ = c.First()
			var lk, _ = c.Last()
			var sk, _ = c.Seek([]byte("b"))
			if fk != nil || lk != nil || sk != nil {
				return fmt.Errorf("closed Tx cursor should not reposition")
			}

			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}
