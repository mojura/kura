package kura

import (
	"bytes"
	"errors"
	"math/rand"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

func Test_Store_PutGetDelete(t *testing.T) {
	var dir = filepath.Join(t.TempDir(), "database")
	s := openTestStore(t, dir)
	var tests = []struct {
		key   []byte
		value []byte
	}{
		{nil, nil},
		{[]byte("inline"), bytes.Repeat([]byte{'i'}, valuelog.InlineLimit)},
		{[]byte("external"), bytes.Repeat([]byte{'e'}, valuelog.InlineLimit+1)},
		{bytes.Repeat([]byte{'k'}, tree.MaxKeySize), []byte("large key")},
	}

	for _, tt := range tests {
		if err := s.Put(bytes.Clone(tt.key), bytes.Clone(tt.value)); err != nil {
			t.Fatal(err)
		}
		assertStoreValue(t, s, tt.key, tt.value)
	}

	if err := s.Put(make([]byte, tree.MaxKeySize+1), nil); !errors.Is(err, ErrKeyTooLarge) {
		t.Fatalf("oversize key: %v", err)
	}
	var external = []byte("external")
	var size = s.live.Load().generation.values.Size()
	if expect := uint64(valuelog.HeaderSize + len(external) + valuelog.InlineLimit + 1); size != expect {
		t.Fatalf("value log size = %d, want %d", size, expect)
	}

	key, value := []byte("inline"), []byte("replacement")
	if err := s.Put(key, value); err != nil {
		t.Fatal(err)
	}
	key[0], value[0] = 'x', 'x'
	assertStoreValue(t, s, []byte("inline"), []byte("replacement"))
	if err := s.Delete(external); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(external); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(external); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted key: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, dir)
	assertStoreValue(t, s, []byte("inline"), []byte("replacement"))
	if _, err := s.Get(external); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted key after reopen: %v", err)
	}
}

func Test_Store_RecoverValueLog(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	var key = []byte("key")
	var first = bytes.Repeat([]byte{1}, 512)
	var second = bytes.Repeat([]byte{2}, 512)
	if err := s.Put(key, first); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(key, second); err != nil {
		t.Fatal(err)
	}
	var g = s.live.Load().generation
	var offset = int64(g.index.Metadata().TxID%2) * disk.PageSize
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(g.dir, indexFile), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := f.WriteAt([]byte{0}, offset)
	if err = errors.Join(writeErr, f.Close()); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, dir)
	assertStoreValue(t, s, key, first)
	if err = s.Put(key, second); err != nil {
		t.Fatal(err)
	}
	assertStoreValue(t, s, key, second)
}

func Test_Store_MixedTreeEdits(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	var model = make(map[string][]byte)
	var random = rand.New(rand.NewSource(1))
	var pool [][]byte
	for i := 0; i < 240; i++ {
		var key = []byte{byte(i >> 8), byte(i)}
		var long = append(bytes.Clone(key), bytes.Repeat([]byte{byte(i)}, tree.MaxKeySize-len(key))...)
		pool = append(pool, key, long)
	}

	var initial []tree.Mutation
	for _, i := range random.Perm(len(pool)) {
		var value = bytes.Repeat([]byte{byte(i)}, 64+i%2)
		initial = append(initial, tree.Mutation{Key: pool[i], Value: value})
		model[string(pool[i])] = value
	}

	if err := s.write(initial); err != nil {
		t.Fatal(err)
	}
	var view = s.live.Load()
	root, err := view.generation.read.ReadNode(view.root)
	if err != nil {
		t.Fatal(err)
	}
	offset, err := root.Child(0, view.root)
	if err != nil {
		t.Fatalf("expected a branched root: %v", err)
	}
	child, err := view.generation.read.ReadNode(offset)
	if err != nil || !child.IsBranch() {
		t.Fatalf("expected a branch below the root, got branch=%t and error %v", child.IsBranch(), err)
	}
	assertStoreContents(t, s, model)

	var prune []tree.Mutation
	for _, key := range pool[:len(pool)/2] {
		prune = append(prune, tree.Mutation{Key: key, Remove: true})
		delete(model, string(key))
	}

	if err = s.write(prune); err != nil {
		t.Fatal(err)
	}
	assertStoreContents(t, s, model)
	for i := 0; i < 6; i++ {
		var edits []tree.Mutation
		for j := 0; j < 80; j++ {
			var key = pool[random.Intn(len(pool))]
			var m = tree.Mutation{Key: key, Remove: random.Intn(3) == 0}
			switch m.Remove {
			case true:
				delete(model, string(key))
			default:
				m.Value = bytes.Repeat([]byte{byte(j)}, 63+j%4)
				model[string(key)] = m.Value
			}
			edits = append(edits, m)
		}

		if err = s.write(edits); err != nil {
			t.Fatal(err)
		}
		assertStoreContents(t, s, model)
	}

	var removeAll []tree.Mutation
	for key := range model {
		removeAll = append(removeAll, tree.Mutation{Key: []byte(key), Remove: true})
	}

	if err = s.write(removeAll); err != nil {
		t.Fatal(err)
	}
	if emptyRoot := s.live.Load().root; emptyRoot != 0 {
		t.Fatalf("empty store root = %d, want 0", emptyRoot)
	}
	assertStoreContents(t, s, nil)
}

func Test_Store_CommitSkipsUnreachableEdits(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	var g = s.live.Load().generation
	var big = bytes.Repeat([]byte{1}, 512)
	var changes = []tree.Mutation{
		{Key: []byte("removed"), Value: big},
		{Key: []byte("removed"), Remove: true},
		{Key: []byte("updated"), Value: big},
		{Key: []byte("updated"), Value: []byte("inline")},
		{Key: []byte("kept"), Value: big},
	}
	if err := s.write(changes); err != nil {
		t.Fatal(err)
	}
	if size := g.values.Size(); size != uint64(len(big)+valuelog.HeaderSize+len("kept")) {
		t.Fatalf("log retained superseded records, size = %d", size)
	}
	if g.index.Metadata().TxID != 1 || g.index.Metadata().PageCount != 3 {
		t.Fatalf("unexpected metadata for one batched leaf: %+v", g.index.Metadata())
	}
	assertStoreContents(t, s, map[string][]byte{"kept": big, "updated": []byte("inline")})
}

func Test_Store_BranchGrowthAndCollapse(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	var (
		keys    [5][]byte
		inline  = bytes.Repeat([]byte{1}, valuelog.InlineLimit)
		initial [4]tree.Mutation
	)

	for i := range keys {
		keys[i] = bytes.Repeat([]byte{byte('a' + i)}, tree.MaxKeySize)
	}

	for i := range initial {
		initial[i] = tree.Mutation{Key: keys[i], Value: inline}
	}

	if err := s.write(initial[:]); err != nil {
		t.Fatal(err)
	}
	var before = s.live.Load()
	root, err := before.generation.read.ReadNode(before.root)
	if err != nil || !root.IsBranch() || root.Count() != 3 {
		t.Fatalf("initial root = %d children, branch=%t, err=%v", root.Count(), root.IsBranch(), err)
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

	var external = bytes.Repeat([]byte{2}, 512)
	// Update an existing child, split the rightmost leaf and its parent, then
	// remove the first child of the left branch while keeping the new root.
	if err = s.write([]tree.Mutation{
		{Key: keys[1], Value: external},
		{Key: keys[4], Value: inline},
		{Key: keys[0], Remove: true},
	}); err != nil {
		t.Fatal(err)
	}
	var after = s.live.Load()
	if root, err = after.generation.read.ReadNode(after.root); err != nil || !root.IsBranch() || root.Count() != 2 {
		t.Fatalf("split root = %d children, branch=%t, err=%v", root.Count(), root.IsBranch(), err)
	}
	left, err := root.Child(0, after.root)
	if err != nil {
		t.Fatal(err)
	}
	branch, err := after.generation.read.ReadNode(left)
	if err != nil || !branch.IsBranch() || branch.Count() != 1 {
		t.Fatalf("pruned branch = %d children, branch=%t, err=%v", branch.Count(), branch.IsBranch(), err)
	}

	for i, key := range keys[:len(initial)] {
		if !it.Next() || !bytes.Equal(it.Key(), key) || !bytes.Equal(it.Value(), inline) {
			t.Fatalf("snapshot entry %d changed after the branch edit: %v", i, it.Err())
		}
	}

	if it.Next() || it.Err() != nil {
		t.Fatalf("snapshot did not exhaust at the original end: %v", it.Err())
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, dir)
	assertStoreContents(t, s, map[string][]byte{
		string(keys[1]): external,
		string(keys[2]): inline,
		string(keys[3]): inline,
		string(keys[4]): inline,
	})

	if err = s.write([]tree.Mutation{
		{Key: keys[3], Remove: true},
		{Key: keys[1], Remove: true},
		{Key: keys[2], Remove: true},
	}); err != nil {
		t.Fatal(err)
	}
	var last = s.live.Load()
	if root, err = last.generation.read.ReadNode(last.root); err != nil || root.IsBranch() || root.Count() != 1 {
		t.Fatalf("collapsed root = %d entries, branch=%t, err=%v", root.Count(), root.IsBranch(), err)
	}
	assertStoreContents(t, s, map[string][]byte{string(keys[4]): inline})
}

func Test_Store_GetDuringGenerationChanges(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	var (
		key    = []byte("key")
		before = bytes.Repeat([]byte{'a'}, 512)
		after  = bytes.Repeat([]byte{'b'}, 65)
		err    error
	)

	if err = s.Put(key, before); err != nil {
		t.Fatal(err)
	}
	var it *Iterator
	if it, err = s.Scan(nil, nil); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := it.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()

	var (
		old     = s.live.Load().generation
		read    = old.read
		block   atomic.Bool
		started = make(chan struct{})
		resume  = make(chan struct{})
		done    = make(chan struct{})
		value   []byte
		readErr error
	)

	block.Store(true)
	old.read = func(offset uint64) (*disk.Page, error) {
		if block.CompareAndSwap(true, false) {
			close(started)
			<-resume
		}
		return read(offset)
	}
	go func() {
		defer close(done)
		value, readErr = s.Get(key)
	}()
	defer func() {
		close(resume)
		<-done
	}()
	select {
	case <-started:
	case <-done:
		t.Fatalf("Get exited before reading its snapshot: %v", readErr)
	}

	if err = s.Put(key, after); err != nil {
		t.Fatal(err)
	}
	assertStoreValue(t, s, key, after)
	if err = s.Compact(); err != nil {
		t.Fatal(err)
	}
	if live := s.live.Load().generation; live == old {
		t.Fatal("compaction did not publish a new generation")
	}
	assertStoreValue(t, s, key, after)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Get(key); !errors.Is(err, ErrClosed) {
		t.Fatalf("Get on closed store returned %v", err)
	}
	if refs := old.refCount(); refs != 2 || old.closed.Load() {
		t.Fatalf("retired generation has %d references (closed=%t), want Get and iterator", refs, old.closed.Load())
	}

	resume <- struct{}{}
	<-done
	if readErr != nil || !bytes.Equal(value, before) {
		t.Fatalf("pinned Get returned %q, %v", value, readErr)
	}
	if refs := old.refCount(); refs != 1 || old.closed.Load() {
		t.Fatalf("retired generation has %d references (closed=%t), want iterator only", refs, old.closed.Load())
	}
	if !it.Next() || !bytes.Equal(it.Key(), key) || !bytes.Equal(it.Value(), before) {
		t.Fatalf("pinned iterator lost the original value: %v", it.Err())
	}
	if it.Next() || it.Err() != nil || old.refCount() != 0 || !old.closed.Load() {
		t.Fatalf("iterator did not exhaust and release the generation: %v", it.Err())
	}
}

func Test_Store_VerifyValueChecksum(t *testing.T) {
	var tests = []struct {
		name           string
		verifyChecksum bool
	}{
		{"default_unverified", false},
		{"verified", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				dir   = t.TempDir()
				key   = []byte("external")
				value = bytes.Repeat([]byte{1}, 512)
				s     *Store
				err   error
			)

			var openStore = func() *Store {
				var opened *Store
				switch tt.verifyChecksum {
				case true:
					opened, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true})
				default:
					opened, err = NewStore(dir)
				}
				if err != nil {
					t.Fatal(err)
				}
				return opened
			}

			s = openStore()
			t.Cleanup(func() {
				if s != nil {
					if closeErr := s.Close(); closeErr != nil {
						t.Error(closeErr)
					}
				}
			})

			if err = s.Put(key, value); err != nil {
				t.Fatal(err)
			}
			assertStoreValue(t, s, key, value)

			var g = s.live.Load().generation
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			s = nil

			log, err := os.OpenFile(filepath.Join(g.dir, valueFile), os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if closeErr := log.Close(); closeErr != nil {
					t.Error(closeErr)
				}
			}()

			// Corrupt value payload byte before reopening so the tail cache sees disk state.
			var valueOffset = int64(valuelog.HeaderSize + len(key))
			if _, err = log.WriteAt([]byte{0xff}, valueOffset); err != nil {
				t.Fatal(err)
			}

			s = openStore()
			got, getErr := s.Get(key)
			it, scanErr := s.Scan(nil, nil)
			if scanErr != nil {
				t.Fatal(scanErr)
			}
			var hasNext = it.Next()
			var scanVal = it.Value()
			scanErr = errors.Join(it.Err(), it.Close())

			switch tt.verifyChecksum {
			case true:
				if !errors.Is(getErr, valuelog.ErrInvalidRecord) {
					t.Fatalf("verified Get on corrupted value returned %v, want ErrInvalidRecord", getErr)
				}
				if hasNext || !errors.Is(scanErr, valuelog.ErrInvalidRecord) {
					t.Fatalf("verified Scan on corrupted value returned next=%t, err=%v, want ErrInvalidRecord", hasNext, scanErr)
				}
			default:
				if getErr != nil || len(got) != len(value) || got[0] != 0xff {
					t.Fatalf("unverified Get on corrupted value returned len=%d, err=%v", len(got), getErr)
				}
				if !hasNext || scanErr != nil || len(scanVal) != len(value) || scanVal[0] != 0xff {
					t.Fatalf("unverified Scan on corrupted value returned next=%t, len=%d, err=%v", hasNext, len(scanVal), scanErr)
				}
			}

			// Compaction must always detect value corruption regardless of VerifyValueChecksum
			// (including when the unmapped tail block was cached by an unverified read).
			if err = s.Compact(); !errors.Is(err, valuelog.ErrInvalidRecord) {
				t.Fatalf("Compact on corrupted value returned %v, want ErrInvalidRecord", err)
			}

			// Close, restore value byte, corrupt key byte, and reopen: both modes must reject.
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			s = nil

			if _, err = log.WriteAt(value[:1], valueOffset); err != nil {
				t.Fatal(err)
			}
			if _, err = log.WriteAt([]byte{'z'}, int64(valuelog.HeaderSize)); err != nil {
				t.Fatal(err)
			}

			s = openStore()
			if _, err = s.Get(key); !errors.Is(err, valuelog.ErrInvalidRecord) {
				t.Fatalf("Get on corrupted key returned %v, want ErrInvalidRecord", err)
			}
			if it, err = s.Scan(nil, nil); err != nil {
				t.Fatal(err)
			}
			if it.Next() || !errors.Is(errors.Join(it.Err(), it.Close()), valuelog.ErrInvalidRecord) {
				t.Fatalf("Scan on corrupted key did not return ErrInvalidRecord: %v", it.Err())
			}
		})
	}
}
