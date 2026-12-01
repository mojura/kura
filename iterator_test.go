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
	if it.Next() || it.Err() != nil || g.refs.Load() != 0 {
		t.Fatalf("iterator did not release its generation: %v", it.Err())
	}
}
