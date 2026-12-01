package kura

import (
	"bytes"
	"errors"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func Test_Store_PutGetDelete(t *testing.T) {
	var dir = filepath.Join(t.TempDir(), "database")
	s := openTestStore(t, dir)
	var tests = []struct {
		key   []byte
		value []byte
	}{
		{nil, nil},
		{[]byte("inline"), bytes.Repeat([]byte{'i'}, maxInlineValue)},
		{[]byte("external"), bytes.Repeat([]byte{'e'}, maxInlineValue+1)},
		{bytes.Repeat([]byte{'k'}, maxKeySize), []byte("large key")},
	}

	for _, tt := range tests {
		if err := s.Put(bytes.Clone(tt.key), bytes.Clone(tt.value)); err != nil {
			t.Fatal(err)
		}
		assertStoreValue(t, s, tt.key, tt.value)
	}

	if err := s.Put(make([]byte, maxKeySize+1), nil); !errors.Is(err, ErrKeyTooLarge) {
		t.Fatalf("oversize key: %v", err)
	}
	var external = []byte("external")
	var size = s.live.Load().generation.values.size.Load()
	if expect := uint64(valueHeaderSize + len(external) + maxInlineValue + 1); size != expect {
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
	var offset = int64(g.index.metaOffset)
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
	for i := 0; i < 96; i++ {
		var key = []byte{byte(i + 50)}
		pool = append(pool, key, bytes.Repeat(key, maxKeySize))
	}

	var initial []mutation
	for _, i := range random.Perm(len(pool)) {
		var value = bytes.Repeat([]byte{byte(i)}, 64+i%2)
		initial = append(initial, mutation{key: pool[i], value: value})
		model[string(pool[i])] = value
	}

	if err := s.commit(initial); err != nil {
		t.Fatal(err)
	}
	var view = s.live.Load()
	root, err := view.generation.readNode(view.root)
	if err != nil {
		t.Fatal(err)
	}
	offset, err := root.child(0, view.root)
	if err != nil {
		t.Fatalf("expected a branched root: %v", err)
	}
	child, err := view.generation.readNode(offset)
	if err != nil || child.kind != nodeBranch {
		t.Fatalf("expected a branch below the root, got kind %d and error %v", child.kind, err)
	}
	assertStoreContents(t, s, model)

	var prune []mutation
	for _, key := range pool[:len(pool)/2] {
		prune = append(prune, mutation{key: key, remove: true})
		delete(model, string(key))
	}

	if err = s.commit(prune); err != nil {
		t.Fatal(err)
	}
	assertStoreContents(t, s, model)
	for i := 0; i < 6; i++ {
		var edits []mutation
		for j := 0; j < 80; j++ {
			var key = pool[random.Intn(len(pool))]
			var m = mutation{key: key, remove: random.Intn(3) == 0}
			if m.remove {
				delete(model, string(key))
			} else {
				m.value = bytes.Repeat([]byte{byte(j)}, 63+j%4)
				model[string(key)] = m.value
			}
			edits = append(edits, m)
		}

		if err = s.commit(edits); err != nil {
			t.Fatal(err)
		}
		assertStoreContents(t, s, model)
	}

	var removeAll []mutation
	for key := range model {
		removeAll = append(removeAll, mutation{key: []byte(key), remove: true})
	}

	if err = s.commit(removeAll); err != nil {
		t.Fatal(err)
	}
	if root := s.live.Load().root; root != 0 {
		t.Fatalf("empty store root = %d, want 0", root)
	}
	assertStoreContents(t, s, nil)
}

func Test_Store_CommitSkipsUnreachableEdits(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	var g = s.live.Load().generation
	var big = bytes.Repeat([]byte{1}, 512)
	var changes = []mutation{
		{key: []byte("removed"), value: big},
		{key: []byte("removed"), remove: true},
		{key: []byte("updated"), value: big},
		{key: []byte("updated"), value: []byte("inline")},
		{key: []byte("kept"), value: big},
	}
	if err := s.commit(changes); err != nil {
		t.Fatal(err)
	}
	if size := g.values.size.Load(); size != uint64(len(big)+valueHeaderSize+len("kept")) {
		t.Fatalf("log retained superseded records, size = %d", size)
	}
	if g.index.meta.txID != 1 || g.index.meta.pageCount != 3 {
		t.Fatalf("unexpected metadata for one batched leaf: %+v", g.index.meta)
	}
	assertStoreContents(t, s, map[string][]byte{"kept": big, "updated": []byte("inline")})
}

func openTestStore(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func assertStoreValue(t *testing.T, s *Store, key, want []byte) {
	t.Helper()
	got, err := s.Get(key)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("Get(%q) returned %q, %v, want %q", key, got, err, want)
	}
	if len(got) == 0 {
		return
	}
	got[0] ^= 1
	got, err = s.Get(key)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("Get(%q) changed after mutating the previous result", key)
	}
}

func assertStoreContents(t *testing.T, s *Store, want map[string][]byte) {
	t.Helper()
	var keys = make([]string, 0, len(want))
	for key := range want {
		keys = append(keys, key)
	}

	slices.Sort(keys)
	it, err := s.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := it.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()
	for i, key := range keys {
		if !it.Next() || string(it.Key()) != key || !bytes.Equal(it.Value(), want[key]) {
			t.Fatalf("scan entry %d does not match the sorted model (error %v)", i, it.Err())
		}
		assertStoreValue(t, s, []byte(key), want[key])
	}

	if it.Next() || it.Err() != nil {
		t.Fatalf("expected scan exhaustion, got extra entry or error %v", it.Err())
	}
}
