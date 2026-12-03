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
		{name: "maximum key", key: bytes.Repeat([]byte{'a'}, tree.MaxKeySize), value: []byte{3}},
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
