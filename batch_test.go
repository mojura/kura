package kura

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

func Test_Batch_ResetAndMutationSafety(t *testing.T) {
	var (
		dir = filepath.Join(t.TempDir(), "database")
		s   = openTestStore(t, dir)
		b   = NewBatch()
	)

	if b.Len() != 0 {
		t.Fatalf("new batch len = %d, want 0", b.Len())
	}

	var (
		k1 = []byte("key-1")
		v1 = []byte("val-1")
		k2 = []byte("key-2")
		v2 = bytes.Repeat([]byte{'e'}, valuelog.InlineLimit+16)
		k3 = []byte("key-del")
	)

	if err := s.Put(k3, []byte("to-delete")); err != nil {
		t.Fatal(err)
	}

	b.Put(k1, v1)
	b.Put(k2, v2)
	b.Put(nil, nil)
	b.Delete(k3)
	if b.Len() != 4 {
		t.Fatalf("batch len = %d, want 4", b.Len())
	}

	// Mutate caller buffers before Apply; batch copies must be unaffected.
	k1[0] = 'X'
	v1[0] = 'X'
	k2[0] = 'X'
	v2[0] = 'X'
	k3[0] = 'X'

	if err := s.Apply(b); err != nil {
		t.Fatal(err)
	}

	assertStoreValue(t, s, []byte("key-1"), []byte("val-1"))
	assertStoreValue(t, s, []byte("key-2"), bytes.Repeat([]byte{'e'}, valuelog.InlineLimit+16))
	assertStoreValue(t, s, nil, nil)
	if _, err := s.Get([]byte("key-del")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted key: got %v, want ErrNotFound", err)
	}

	var (
		bufCap     = cap(b.buf)
		entriesCap = cap(b.entries)
		mutsCap    = cap(b.muts)
	)

	b.Reset()
	if b.Len() != 0 {
		t.Fatalf("reset batch len = %d, want 0", b.Len())
	}
	if cap(b.buf) != bufCap || cap(b.entries) != entriesCap || cap(b.muts) != mutsCap {
		t.Fatalf("reset lost capacity: buf %d->%d, entries %d->%d, muts %d->%d",
			bufCap, cap(b.buf), entriesCap, cap(b.entries), mutsCap, cap(b.muts))
	}

	b.Put([]byte("key-1"), []byte("val-1-v2"))
	b.Delete([]byte("key-2"))
	if err := s.Apply(b); err != nil {
		t.Fatal(err)
	}

	assertStoreValue(t, s, []byte("key-1"), []byte("val-1-v2"))
	if _, err := s.Get([]byte("key-2")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second batch delete: got %v, want ErrNotFound", err)
	}
}

func Test_Store_Apply_Atomicity(t *testing.T) {
	const (
		keyCount   = 10
		iterations = 80
	)

	var (
		dir = filepath.Join(t.TempDir(), "database")
		s   = openTestStore(t, dir)
		b   = NewBatch()
	)

	for i := range keyCount {
		b.Put([]byte(fmt.Sprintf("k/%02d", i)), []byte("0"))
	}

	b.Put([]byte("toggle/even"), []byte("0"))
	if err := s.Apply(b); err != nil {
		t.Fatal(err)
	}

	var (
		txBefore = s.live.Load().generation.index.Metadata().TxID
		stop     atomic.Bool
		errCh    = make(chan error, 4)
		wg       sync.WaitGroup
	)

	// Snapshot scanner: must never observe mixed generations or inconsistent toggle keys.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			var (
				it  *Cursor
				err error
			)

			if it, err = s.Scan(nil, nil); err != nil {
				errCh <- err
				return
			}

			var (
				gen          = ""
				seenKeys     int
				hasEven      bool
				hasOdd       bool
				evenVal      string
				oddVal       string
				inconsistent error
			)

			for kBytes, _ := it.Next(); kBytes != nil; kBytes, _ = it.Next() {
				var (
					k = string(it.Key())
					v = string(it.Value())
				)

				switch k {
				case "toggle/even":
					hasEven = true
					evenVal = v
				case "toggle/odd":
					hasOdd = true
					oddVal = v
				default:
					seenKeys++
					switch {
					case gen == "":
						gen = v
					case v != gen:
						inconsistent = fmt.Errorf("partial batch observed: key %q had gen %q, expected %q", k, v, gen)
					}
				}
			}

			if err = errors.Join(it.Err(), it.Close()); err != nil {
				errCh <- err
				return
			}
			if inconsistent != nil {
				errCh <- inconsistent
				return
			}
			if seenKeys != keyCount {
				errCh <- fmt.Errorf("seen %d keys, want %d", seenKeys, keyCount)
				return
			}

			var genNum int
			if genNum, err = strconv.Atoi(gen); err != nil {
				errCh <- fmt.Errorf("invalid generation %q: %w", gen, err)
				return
			}

			switch genNum % 2 {
			case 0:
				if !hasEven || hasOdd || evenVal != gen {
					errCh <- fmt.Errorf("even gen %d inconsistent: hasEven=%v(%q) hasOdd=%v(%q)", genNum, hasEven, evenVal, hasOdd, oddVal)
					return
				}
			default:
				if hasEven || !hasOdd || oddVal != gen {
					errCh <- fmt.Errorf("odd gen %d inconsistent: hasEven=%v(%q) hasOdd=%v(%q)", genNum, hasEven, evenVal, hasOdd, oddVal)
					return
				}
			}
		}
	}()

	// Concurrent View reader.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			var err = s.View(func(tx *Tx) error {
				val, getErr := tx.Get([]byte("k/05"))
				if getErr != nil {
					return getErr
				}
				if _, convErr := strconv.Atoi(string(val)); convErr != nil {
					return fmt.Errorf("view corrupted value %q: %w", string(val), convErr)
				}
				return nil
			})
			if err != nil {
				errCh <- err
				return
			}
		}
	}()

	// Concurrent Read reader.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			var err = s.Read([]byte("k/09"), func(r io.ReadSeeker) error {
				var (
					data    []byte
					readErr error
				)

				if data, readErr = io.ReadAll(r); readErr != nil {
					return readErr
				}
				if _, convErr := strconv.Atoi(string(data)); convErr != nil {
					return fmt.Errorf("read corrupted value %q: %w", string(data), convErr)
				}
				return nil
			})
			if err != nil {
				errCh <- err
				return
			}
		}
	}()

	for gen := 1; gen <= iterations; gen++ {
		var val = []byte(strconv.Itoa(gen))
		b.Reset()
		for i := range keyCount {
			b.Put([]byte(fmt.Sprintf("k/%02d", i)), val)
		}

		switch gen % 2 {
		case 0:
			b.Put([]byte("toggle/even"), val)
			b.Delete([]byte("toggle/odd"))
		default:
			b.Put([]byte("toggle/odd"), val)
			b.Delete([]byte("toggle/even"))
		}

		if err := s.Apply(b); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatal(err)
		}
	}

	stop.Store(true)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}

	var txAfter = s.live.Load().generation.index.Metadata().TxID
	if txAfter-txBefore != iterations {
		t.Fatalf("txID advanced by %d for %d batches, want %d", txAfter-txBefore, iterations, iterations)
	}
}

func Test_Store_Apply_DuplicateKeys(t *testing.T) {
	type op struct {
		key    string
		val    string
		remove bool
	}
	type testcase struct {
		name    string
		seed    map[string]string
		ops     []op
		present map[string]string
		absent  []string
	}

	var (
		extA  = string(bytes.Repeat([]byte{'a'}, valuelog.InlineLimit+8))
		extB  = string(bytes.Repeat([]byte{'b'}, valuelog.InlineLimit+8))
		tests = []testcase{
			{
				name: "small batch put-put and put-delete and delete-put",
				seed: map[string]string{
					"a": "old-a",
					"b": "old-b",
					"c": "old-c",
				},
				ops: []op{
					{key: "a", val: "a-1"},
					{key: "a", val: "a-2"},
					{key: "b", val: "b-1"},
					{key: "b", remove: true},
					{key: "c", remove: true},
					{key: "c", val: "c-2"},
				},
				present: map[string]string{
					"a": "a-2",
					"c": "c-2",
				},
				absent: []string{"b"},
			},
			{
				name: "large unsorted batch >=8 ops exercises ApplySorted",
				seed: map[string]string{
					"k0": "seed-0",
					"k1": "seed-1",
					"k2": "seed-2",
					"k3": "seed-3",
				},
				ops: []op{
					{key: "k3", val: extA},
					{key: "k1", remove: true},
					{key: "k2", val: "k2-1"},
					{key: "k0", val: "k0-1"},
					{key: "k3", remove: true},
					{key: "k1", val: "k1-revived"},
					{key: "k2", val: extB},
					{key: "k0", remove: true},
					{key: "k0", val: "k0-final"},
					{key: "k4", val: "k4-1"},
					{key: "k4", remove: true},
				},
				present: map[string]string{
					"k0": "k0-final",
					"k1": "k1-revived",
					"k2": extB,
				},
				absent: []string{"k3", "k4"},
			},
			{
				name: "large presorted batch >=8 ops with adjacent duplicates",
				seed: map[string]string{
					"a": "seed-a",
					"b": "seed-b",
				},
				ops: []op{
					{key: "a", val: "a-1"},
					{key: "a", remove: true},
					{key: "b", remove: true},
					{key: "b", val: "b-1"},
					{key: "b", val: "b-2"},
					{key: "c", val: "c-1"},
					{key: "c", val: "c-2"},
					{key: "d", val: "d-1"},
					{key: "d", remove: true},
				},
				present: map[string]string{
					"b": "b-2",
					"c": "c-2",
				},
				absent: []string{"a", "d"},
			},
		}
	)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				dir = filepath.Join(t.TempDir(), "database")
				s   = openTestStore(t, dir)
				b   = NewBatch()
			)

			for k, v := range tt.seed {
				if err := s.Put([]byte(k), []byte(v)); err != nil {
					t.Fatal(err)
				}
			}

			for _, o := range tt.ops {
				switch o.remove {
				case true:
					b.Delete([]byte(o.key))
				default:
					b.Put([]byte(o.key), []byte(o.val))
				}
			}

			if err := s.Apply(b); err != nil {
				t.Fatal(err)
			}

			for k, want := range tt.present {
				assertStoreValue(t, s, []byte(k), []byte(want))
			}

			for _, k := range tt.absent {
				if _, err := s.Get([]byte(k)); !errors.Is(err, ErrNotFound) {
					t.Fatalf("key %q: got %v, want ErrNotFound", k, err)
				}
			}
		})
	}
}

func Test_Store_Apply_ValidationFailure(t *testing.T) {
	type testcase struct {
		name    string
		build   func(b *Batch)
		wantErr error
	}

	var (
		bigKey = make([]byte, tree.MaxKeySize+1)
		tests  = []testcase{
			{
				name: "oversized put key mid-batch",
				build: func(b *Batch) {
					b.Put([]byte("new-1"), []byte("v1"))
					b.Delete([]byte("existing"))
					b.Put(bigKey, []byte("bad"))
					b.Put([]byte("new-2"), []byte("v2"))
				},
				wantErr: ErrKeyTooLarge,
			},
			{
				name: "oversized delete key at end",
				build: func(b *Batch) {
					b.Put([]byte("new-1"), []byte("v1"))
					b.Delete([]byte("existing"))
					b.Delete(bigKey)
				},
				wantErr: ErrKeyTooLarge,
			},
			{
				name: "oversized value mid-batch",
				build: func(b *Batch) {
					b.Put([]byte("new-1"), []byte("v1"))
					b.Delete([]byte("existing"))
					b.entries = append(b.entries, batchEntry{
						keyLen: 1,
						valLen: math.MaxUint32 + 1,
					})
					b.Put([]byte("new-2"), []byte("v2"))
				},
				wantErr: ErrValueTooLarge,
			},
		}
	)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				dir = filepath.Join(t.TempDir(), "database")
				s   = openTestStore(t, dir)
				b   = NewBatch()
			)

			if err := s.Put([]byte("existing"), []byte("keep")); err != nil {
				t.Fatal(err)
			}

			tt.build(b)
			if err := s.Apply(b); !errors.Is(err, tt.wantErr) {
				t.Fatalf("Apply err = %v, want %v", err, tt.wantErr)
			}

			assertStoreValue(t, s, []byte("existing"), []byte("keep"))
			for _, k := range []string{"new-1", "new-2"} {
				if _, err := s.Get([]byte(k)); !errors.Is(err, ErrNotFound) {
					t.Fatalf("unexpected mutation for %q: %v", k, err)
				}
			}
		})
	}
}

func Test_Store_Apply_EdgeCasesAndPersistence(t *testing.T) {
	var (
		dir = filepath.Join(t.TempDir(), "database")
		s   = openTestStore(t, dir)
	)

	if err := s.Apply(nil); err != nil {
		t.Fatalf("Apply(nil) = %v, want nil", err)
	}
	if err := s.Apply(NewBatch()); err != nil {
		t.Fatalf("Apply(empty) = %v, want nil", err)
	}

	if err := s.Put([]byte("gone"), []byte("before")); err != nil {
		t.Fatal(err)
	}

	var (
		b   = NewBatch()
		ext = bytes.Repeat([]byte{'p'}, valuelog.InlineLimit+64)
	)

	b.Put([]byte("inline"), []byte("hello"))
	b.Put([]byte("external"), ext)
	b.Delete([]byte("gone"))
	if err := s.Apply(b); err != nil {
		t.Fatal(err)
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	if err := s.Apply(nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Apply(nil) = %v, want ErrClosed", err)
	}
	if err := s.Apply(NewBatch()); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Apply(empty) = %v, want ErrClosed", err)
	}
	if err := s.Apply(b); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Apply(non-empty) = %v, want ErrClosed", err)
	}

	s = openTestStore(t, dir)
	assertStoreValue(t, s, []byte("inline"), []byte("hello"))
	assertStoreValue(t, s, []byte("external"), ext)
	if _, err := s.Get([]byte("gone")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted key after reopen: %v", err)
	}
}

func Test_Store_Apply_ConcurrentCompact(t *testing.T) {
	var (
		dir = filepath.Join(t.TempDir(), "database")
		s   = openTestStore(t, dir)
	)

	var seed = NewBatch()
	for i := range 20 {
		seed.Put([]byte(fmt.Sprintf("k/%02d", i)), bytes.Repeat([]byte{byte('a' + i%26)}, valuelog.InlineLimit+32))
	}

	if err := s.Apply(seed); err != nil {
		t.Fatal(err)
	}

	// Deterministically commit a multi-key batch during compaction's delta-recording window.
	s.compactHook = func() error {
		var mid = NewBatch()
		mid.Put([]byte("k/00"), []byte("updated-mid"))
		mid.Delete([]byte("k/01"))
		mid.Put([]byte("k/02"), []byte("temp"))
		mid.Delete([]byte("k/02"))
		mid.Delete([]byte("k/03"))
		mid.Put([]byte("k/03"), []byte("revived-mid"))
		mid.Put([]byte("k/99"), bytes.Repeat([]byte{'z'}, valuelog.InlineLimit+64))
		return s.Apply(mid)
	}

	if err := s.Compact(); err != nil {
		t.Fatal(err)
	}
	s.compactHook = nil

	assertStoreValue(t, s, []byte("k/00"), []byte("updated-mid"))
	if _, err := s.Get([]byte("k/01")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("k/01 after compact: %v", err)
	}
	if _, err := s.Get([]byte("k/02")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("k/02 after compact: %v", err)
	}
	assertStoreValue(t, s, []byte("k/03"), []byte("revived-mid"))
	assertStoreValue(t, s, []byte("k/99"), bytes.Repeat([]byte{'z'}, valuelog.InlineLimit+64))

	// Race concurrent Apply batches against repeated Compact calls.
	var (
		errCh = make(chan error, 2)
		done  = make(chan struct{})
		wg    sync.WaitGroup
	)

	wg.Add(1)
	go func() {
		defer wg.Done()
		var b = NewBatch()
		for round := range 25 {
			b.Reset()
			var val = []byte(fmt.Sprintf("round-%02d", round))
			for i := range 12 {
				b.Put([]byte(fmt.Sprintf("race/%02d", i)), val)
			}

			if round > 0 {
				b.Delete([]byte(fmt.Sprintf("ephemeral/%02d", round-1)))
			}
			b.Put([]byte(fmt.Sprintf("ephemeral/%02d", round)), val)
			if err := s.Apply(b); err != nil {
				errCh <- err
				return
			}
		}

		close(done)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				if err := s.Compact(); err != nil {
					errCh <- err
					return
				}
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s = openTestStore(t, dir)
	for i := range 12 {
		assertStoreValue(t, s, []byte(fmt.Sprintf("race/%02d", i)), []byte("round-24"))
	}

	assertStoreValue(t, s, []byte("ephemeral/24"), []byte("round-24"))
	if _, err := s.Get([]byte("ephemeral/23")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ephemeral/23 after reopen: %v", err)
	}
}
