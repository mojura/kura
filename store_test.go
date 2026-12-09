package kura

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
		{bytes.Repeat([]byte{'k'}, tree.MaxKeySize-len(rootBucketPrefix)), []byte("large key")},
	}

	for _, tt := range tests {
		if err := s.Put(bytes.Clone(tt.key), bytes.Clone(tt.value)); err != nil {
			t.Fatal(err)
		}
		assertStoreValue(t, s, tt.key, tt.value)
	}

	if err := s.Put(make([]byte, tree.MaxKeySize-len(rootBucketPrefix)+1), nil); !errors.Is(err, ErrKeyTooLarge) {
		t.Fatalf("oversize key: %v", err)
	}
	var external = []byte("external")
	var size = s.live.Load().generation.values.Size()
	if expect := uint64(valuelog.HeaderSize + len(rootBucketPrefix) + len(external) + valuelog.InlineLimit + 1); size != expect {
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

func Test_NewStore_unsupportedFormatVersion(t *testing.T) {
	type testcase struct {
		name  string
		magic string
	}

	var tests = []testcase{
		{name: "older format KURA0001", magic: "KURA0001"},
		{name: "future format KURA0003", magic: "KURA0003"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				dir   = t.TempDir()
				key   = []byte("k")
				value = []byte("v")
			)

			s, err := NewStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Put(key, value); err != nil {
				_ = s.Close()
				t.Fatal(err)
			}

			var indexPath = filepath.Join(s.live.Load().generation.dir, indexFile)
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}

			var origHeader [disk.DataStart]byte
			f, err := os.OpenFile(indexPath, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.ReadAt(origHeader[:], 0); err != nil {
				_ = f.Close()
				t.Fatal(err)
			}
			for _, off := range []int64{0, disk.PageSize} {
				if _, err = f.WriteAt([]byte(tt.magic), off); err != nil {
					_ = f.Close()
					t.Fatal(err)
				}
			}

			if err = f.Close(); err != nil {
				t.Fatal(err)
			}

			reopened, openErr := NewStore(dir)
			if reopened != nil {
				_ = reopened.Close()
			}
			if !errors.Is(openErr, ErrUnsupportedFormatVersion) {
				t.Fatalf("NewStore error = %v, want %v", openErr, ErrUnsupportedFormatVersion)
			}
			if !strings.Contains(openErr.Error(), tt.magic) {
				t.Fatalf("NewStore error = %q, want format %q", openErr.Error(), tt.magic)
			}

			// Restore valid superblocks and verify the store lock was released.
			f, err = os.OpenFile(indexPath, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.WriteAt(origHeader[:], 0); err != nil {
				_ = f.Close()
				t.Fatal(err)
			}
			if err = f.Close(); err != nil {
				t.Fatal(err)
			}

			s = openTestStore(t, dir)
			assertStoreValue(t, s, key, value)
		})
	}
}

func Test_Store_MixedTreeEdits(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	var model = make(map[string][]byte)
	var random = rand.New(rand.NewSource(1))
	var pool [][]byte
	for i := 0; i < 240; i++ {
		var key = []byte{byte(i >> 8), byte(i)}
		var long = append(bytes.Clone(key), bytes.Repeat([]byte{byte(i)}, tree.MaxKeySize-len(rootBucketPrefix)-len(key))...)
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
	if size := g.values.Size(); size != uint64(len(big)+valuelog.HeaderSize+len(rootBucketPrefix)+len("kept")) {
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
		keys[i] = bytes.Repeat([]byte{byte('a' + i)}, tree.MaxKeySize-len(rootBucketPrefix))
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
		if k, _ := it.Next(); k == nil || !bytes.Equal(it.Key(), key) || !bytes.Equal(it.Value(), inline) {
			t.Fatalf("snapshot entry %d changed after the branch edit: %v", i, it.Err())
		}
	}

	if k, _ := it.Next(); k != nil || it.Err() != nil {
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
	var it *Cursor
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
		t.Fatalf("retired generation has %d references (closed=%t), want Get and cursor", refs, old.closed.Load())
	}

	resume <- struct{}{}
	<-done
	if readErr != nil || !bytes.Equal(value, before) {
		t.Fatalf("pinned Get returned %q, %v", value, readErr)
	}
	if refs := old.refCount(); refs != 1 || old.closed.Load() {
		t.Fatalf("retired generation has %d references (closed=%t), want cursor only", refs, old.closed.Load())
	}
	if k, _ := it.Next(); k == nil || !bytes.Equal(it.Key(), key) || !bytes.Equal(it.Value(), before) {
		t.Fatalf("pinned cursor lost the original value: %v", it.Err())
	}

	if k, _ := it.Next(); k != nil || it.Err() != nil || old.refCount() != 0 || !old.closed.Load() {
		t.Fatalf("cursor did not exhaust and release the generation: %v", it.Err())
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
			var valueOffset = int64(valuelog.HeaderSize + len(rootBucketPrefix) + len(key))
			if _, err = log.WriteAt([]byte{0xff}, valueOffset); err != nil {
				t.Fatal(err)
			}

			s = openStore()
			got, getErr := s.Get(key)
			it, scanErr := s.Scan(nil, nil)
			if scanErr != nil {
				t.Fatal(scanErr)
			}
			var k, _ = it.Next()
			var hasNext = k != nil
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
			if k, _ := it.Next(); k != nil || !errors.Is(errors.Join(it.Err(), it.Close()), valuelog.ErrInvalidRecord) {
				t.Fatalf("Scan on corrupted key did not return ErrInvalidRecord: %v", it.Err())
			}
		})
	}
}

func countOpenFDs(t *testing.T) (count int, supported bool) {
	t.Helper()
	var fdDir string
	switch runtime.GOOS {
	case "darwin":
		fdDir = "/dev/fd"
	case "linux":
		fdDir = "/proc/self/fd"
	default:
		return 0, false
	}

	entries, err := os.ReadDir(fdDir)
	if err != nil {
		t.Fatalf("read %s: %v", fdDir, err)
	}

	return len(entries), true
}

func assertNoMappedDirLeak(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		return
	}

	data, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		t.Fatalf("read /proc/self/maps: %v", err)
	}
	if strings.Contains(string(data), dir) {
		t.Fatalf("process retained mmap referencing %q", dir)
	}
}

func waitGoroutinesAtMost(t *testing.T, limit int) {
	t.Helper()
	var deadline = time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > limit && time.Now().Before(deadline) {
		runtime.Gosched()
		time.Sleep(5 * time.Millisecond)
	}

	if got := runtime.NumGoroutine(); got > limit {
		var buf = make([]byte, 64<<10)
		var n = runtime.Stack(buf, true)
		t.Fatalf("leaked goroutines: got %d, baseline <= %d\n%s", got, limit, buf[:n])
	}
}

func Test_Store_ErrorPathsNoFDOrGoroutineOrMmapLeaks(t *testing.T) {
	// Settle any transient runtime goroutines from earlier tests before capturing baseline.
	runtime.GC()
	var baseGoroutines = runtime.NumGoroutine()
	var baseFDs, hasFDs = countOpenFDs(t)

	t.Run("NewStoreWithOptions error paths", func(t *testing.T) {
		var subGoroutines = runtime.NumGoroutine()
		var (
			root       = t.TempDir()
			missingDir = filepath.Join(root, "no-such-parent", "store")
			filePath   = filepath.Join(root, "regular-file")
		)

		if err := os.WriteFile(filePath, []byte("not a dir"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Create a multi-segment (>4 MiB) store so partial recovery errors exercise unmapping.
		var partialDir = filepath.Join(root, "partial-open")
		seedStore, err := NewStoreWithOptions(partialDir, Options{SyncMode: SyncNone})
		if err != nil {
			t.Fatal(err)
		}

		var seed = make([]tree.Mutation, 2400)
		var bigVal = bytes.Repeat([]byte{'v'}, 2048)
		for i := range seed {
			var prefix = fmt.Sprintf("leak-%05d-", i)
			var key = append([]byte(prefix), bytes.Repeat([]byte{'k'}, 1800-len(prefix))...)
			seed[i] = tree.Mutation{Key: key, Value: bigVal}
		}

		if err = seedStore.write(seed); err != nil {
			_ = seedStore.Close()
			t.Fatal(err)
		}

		var genDir = seedStore.live.Load().generation.dir
		if size := seedStore.live.Load().generation.index.Metadata().PageCount * disk.PageSize; size <= 4<<20 {
			_ = seedStore.Close()
			t.Fatalf("expected > 4 MiB index for mmap partial-open test, got %d", size)
		}
		if err = seedStore.Close(); err != nil {
			t.Fatal(err)
		}

		// Remove values.log while leaving valid >4 MiB mapped index intact.
		if err = os.Remove(filepath.Join(genDir, valueFile)); err != nil {
			t.Fatal(err)
		}

		// Prepare invalid CURRENT and corrupt-index directories.
		var badManifestDir = filepath.Join(root, "bad-manifest")
		if err = os.Mkdir(badManifestDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(badManifestDir, currentFile), []byte("../escape\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		var missingGenDir = filepath.Join(root, "missing-gen")
		if err = os.Mkdir(missingGenDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(missingGenDir, currentFile), []byte("gen-does-not-exist\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		var corruptIdxDir = filepath.Join(root, "corrupt-index")
		if err = os.MkdirAll(filepath.Join(corruptIdxDir, "gen-bad"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(corruptIdxDir, currentFile), []byte("gen-bad\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(corruptIdxDir, "gen-bad", indexFile), make([]byte, disk.DataStart), 0o600); err != nil {
			t.Fatal(err)
		}

		// Locked directory check.
		var lockedDir = filepath.Join(root, "locked")
		owner, err := NewStore(lockedDir)
		if err != nil {
			t.Fatal(err)
		}

		for range 4 {
			if _, err = NewStoreWithOptions(root, Options{SyncMode: SyncMode(99)}); !errors.Is(err, ErrInvalidSyncMode) {
				_ = owner.Close()
				t.Fatalf("invalid SyncMode = %v, want ErrInvalidSyncMode", err)
			}
			if _, err = NewStore(missingDir); err == nil {
				_ = owner.Close()
				t.Fatal("expected missing parent dir to fail")
			}
			if _, err = NewStore(filePath); err == nil {
				_ = owner.Close()
				t.Fatal("expected regular file path to fail")
			}
			if _, err = NewStore(lockedDir); !errors.Is(err, ErrStoreLocked) {
				_ = owner.Close()
				t.Fatalf("locked store = %v, want ErrStoreLocked", err)
			}
			if _, err = NewStore(badManifestDir); err == nil {
				_ = owner.Close()
				t.Fatal("expected bad manifest to fail")
			}
			if _, err = NewStore(missingGenDir); err == nil {
				_ = owner.Close()
				t.Fatal("expected missing generation dir to fail")
			}
			if _, err = NewStore(corruptIdxDir); err == nil {
				_ = owner.Close()
				t.Fatal("expected corrupt index to fail")
			}
			if _, err = NewStore(partialDir); err == nil {
				_ = owner.Close()
				t.Fatal("expected missing values.log after index mmap to fail")
			}
		}

		if err = owner.Close(); err != nil {
			t.Fatal(err)
		}

		assertNoMappedDirLeak(t, root)
		waitGoroutinesAtMost(t, subGoroutines)
		if hasFDs {
			if gotFDs, _ := countOpenFDs(t); gotFDs != baseFDs {
				t.Fatalf("open FDs after NewStore errors = %d, want %d", gotFDs, baseFDs)
			}
		}
	})

	t.Run("failed Compact cleans multi-segment dst FDs and mmaps", func(t *testing.T) {
		var subGoroutines = runtime.NumGoroutine()
		var dir = t.TempDir()
		s, err := NewStoreWithOptions(dir, Options{SyncMode: SyncNone})
		if err != nil {
			t.Fatal(err)
		}

		// Build >4 MiB index and >4 MiB values.log so dst.rebuild maps segments in both files.
		var seed = make([]tree.Mutation, 2400)
		var bigVal = bytes.Repeat([]byte{'m'}, 2048)
		for i := range seed {
			var prefix = fmt.Sprintf("cmp-leak-%05d-", i)
			var key = append([]byte(prefix), bytes.Repeat([]byte{'k'}, 1800-len(prefix))...)
			seed[i] = tree.Mutation{Key: key, Value: bigVal}
		}

		if err = s.write(seed); err != nil {
			_ = s.Close()
			t.Fatal(err)
		}

		var (
			oldGen         = s.live.Load().generation
			errPhase2      = errors.New("injected phase 2 compact failure")
			errPhase3      = errors.New("injected phase 3 compact failure")
			openFDs, _     = countOpenFDs(t)
			openGoroutines = runtime.NumGoroutine()
		)

		s.compactHook = func() error {
			return errPhase2
		}

		for range 3 {
			if err = s.Compact(); !errors.Is(err, errPhase2) {
				_ = s.Close()
				t.Fatalf("Compact phase 2 = %v, want %v", err, errPhase2)
			}

			entries, globErr := filepath.Glob(filepath.Join(dir, generationPrefix+"*"))
			if globErr != nil || len(entries) != 1 || entries[0] != oldGen.dir {
				_ = s.Close()
				t.Fatalf("leftover dst dirs after failed Compact: %v, %v", entries, globErr)
			}
			manifests, mErr := filepath.Glob(filepath.Join(dir, ".current-*"))
			if mErr != nil || len(manifests) != 0 {
				_ = s.Close()
				t.Fatalf("leftover temp manifests: %v, %v", manifests, mErr)
			}
		}

		if hasFDs {
			if gotFDs, _ := countOpenFDs(t); gotFDs != openFDs {
				_ = s.Close()
				t.Fatalf("open FDs after failed Phase 2 Compact = %d, want %d", gotFDs, openFDs)
			}
		}
		waitGoroutinesAtMost(t, openGoroutines)

		// Also fail in Phase 3 (after preparePublish created manifest and dst mapped segments).
		s.compactHook = func() error {
			oldGen.index.BlockWrites(errPhase3)
			return nil
		}
		if err = s.Compact(); !errors.Is(err, errPhase3) {
			_ = s.Close()
			t.Fatalf("Compact phase 3 = %v, want %v", err, errPhase3)
		}

		manifests, mErr := filepath.Glob(filepath.Join(dir, ".current-*"))
		if mErr != nil || len(manifests) != 0 {
			_ = s.Close()
			t.Fatalf("leftover temp manifests after Phase 3 failure: %v, %v", manifests, mErr)
		}

		if err = s.Close(); err != nil {
			t.Fatal(err)
		}

		if _, mapped := oldGen.index.ReadMapped(disk.DataStart); mapped {
			t.Fatal("index remained mapped after Close")
		}
		if _, mapped, _ := oldGen.values.ReadMappedView(seed[0].Key, valuelog.Ref{Offset: 0, Length: uint32(len(bigVal))}, false); mapped {
			t.Fatal("values log remained mapped after Close")
		}

		assertNoMappedDirLeak(t, dir)
		waitGoroutinesAtMost(t, subGoroutines)
		if hasFDs {
			if gotFDs, _ := countOpenFDs(t); gotFDs != baseFDs {
				t.Fatalf("open FDs after Compact/Close = %d, want %d", gotFDs, baseFDs)
			}
		}
	})

	t.Run("concurrent Close with readers writers and compactors", func(t *testing.T) {
		var subGoroutines = runtime.NumGoroutine()
		const keyCount = 64
		for round := range 4 {
			var dir = t.TempDir()
			s, err := NewStoreWithOptions(dir, Options{VerifyValueChecksum: true, SyncMode: SyncNone})
			if err != nil {
				t.Fatal(err)
			}

			var keys = make([][]byte, keyCount)
			var seed = make([]tree.Mutation, keyCount)
			var val = bytes.Repeat([]byte{byte(round + 1)}, 256)
			for i := range keyCount {
				keys[i] = []byte(fmt.Sprintf("close-race-%03d", i))
				seed[i] = tree.Mutation{Key: keys[i], Value: val}
			}

			if err = s.write(seed); err != nil {
				_ = s.Close()
				t.Fatal(err)
			}

			var (
				gensMu sync.Mutex
				gens   = []*generation{s.live.Load().generation}
				wg     sync.WaitGroup
			)

			// Readers (Get, View, Read, Scan).
			for r := range 4 {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					for step := 0; ; step++ {
						var k = keys[(id+step)%keyCount]
						switch step % 4 {
						case 0:
							_, gErr := s.Get(k)
							if gErr != nil && !errors.Is(gErr, ErrClosed) && !errors.Is(gErr, ErrNotFound) {
								t.Errorf("Get: %v", gErr)
								return
							}
							if errors.Is(gErr, ErrClosed) {
								return
							}
						case 1:
							vErr := s.View(func(tx *Tx) error {
								_, getErr := tx.Get(k)
								return getErr
							})
							if vErr != nil && !errors.Is(vErr, ErrClosed) && !errors.Is(vErr, ErrNotFound) {
								t.Errorf("View: %v", vErr)
								return
							}
							if errors.Is(vErr, ErrClosed) {
								return
							}
						case 2:
							rErr := s.Read(k, func(rd io.ReadSeeker) error {
								_, ioErr := io.ReadAll(rd)
								return ioErr
							})
							if rErr != nil && !errors.Is(rErr, ErrClosed) && !errors.Is(rErr, ErrNotFound) {
								t.Errorf("Read: %v", rErr)
								return
							}
							if errors.Is(rErr, ErrClosed) {
								return
							}
						default:
							it, sErr := s.Scan(k, nil)
							if sErr != nil {
								if !errors.Is(sErr, ErrClosed) {
									t.Errorf("Scan: %v", sErr)
								}
								return
							}
							for k, _ := it.Next(); k != nil; k, _ = it.Next() {
							}

							if closeErr := errors.Join(it.Err(), it.Close()); closeErr != nil {
								t.Errorf("Scan close: %v", closeErr)
								return
							}
						}
					}
				}(r)
			}

			// Writers.
			for w := range 2 {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					for step := 0; ; step++ {
						var k = keys[(id*17+step)%keyCount]
						var wErr error
						switch step % 3 {
						case 0:
							wErr = s.Delete(k)
						default:
							wErr = s.Put(k, val)
						}
						if wErr != nil {
							if !errors.Is(wErr, ErrClosed) {
								t.Errorf("writer: %v", wErr)
							}
							return
						}
					}
				}(w)
			}

			// Compactor.
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					var cErr = s.Compact()
					if live := s.live.Load(); live != nil {
						gensMu.Lock()
						gens = append(gens, live.generation)
						gensMu.Unlock()
					}
					if cErr != nil {
						if !errors.Is(cErr, ErrClosed) {
							t.Errorf("Compact: %v", cErr)
						}
						return
					}
				}
			}()

			time.Sleep(15 * time.Millisecond)

			// Concurrent double Close.
			var closeErrs = make(chan error, 2)
			for range 2 {
				go func() {
					closeErrs <- s.Close()
				}()
			}

			for range 2 {
				if cErr := <-closeErrs; cErr != nil {
					wg.Wait()
					t.Fatalf("round %d Close: %v", round, cErr)
				}
			}

			wg.Wait()

			gensMu.Lock()
			for i, g := range gens {
				if !g.retired.Load() || !g.closed.Load() || g.refCount() != 0 || g.refs.Load() != 0 {
					gensMu.Unlock()
					t.Fatalf("round %d gen %d leaked: retired=%t closed=%t refCount=%d refs=%d",
						round, i, g.retired.Load(), g.closed.Load(), g.refCount(), g.refs.Load())
				}
			}

			gensMu.Unlock()

			assertNoMappedDirLeak(t, dir)
		}

		waitGoroutinesAtMost(t, subGoroutines)
		if hasFDs {
			if gotFDs, _ := countOpenFDs(t); gotFDs != baseFDs {
				t.Fatalf("open FDs after concurrent Close stress = %d, want %d", gotFDs, baseFDs)
			}
		}
	})

	waitGoroutinesAtMost(t, baseGoroutines)
	if hasFDs {
		if gotFDs, _ := countOpenFDs(t); gotFDs != baseFDs {
			t.Fatalf("open FDs at end of leak audit = %d, want %d", gotFDs, baseFDs)
		}
	}
}

func Test_Store_EdgeAndErrorPaths(t *testing.T) {
	t.Run("zero_store_update_nil", func(t *testing.T) {
		var s Store
		if err := s.Update(nil); !errors.Is(err, ErrClosed) {
			t.Fatalf("zero Store.Update(nil) = %v, want ErrClosed", err)
		}
	})

	t.Run("scanBuckets_invalid_framing_and_scanRaw_empty_start", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		if err := s.writeRaw([]tree.Mutation{
			{Key: []byte{bucketSegmentSep, 5, 'a'}, Value: []byte("bad")},
		}); err != nil {
			t.Fatal(err)
		}

		if err := s.ScanBuckets(func(string, *Bucket) error { return nil }); err == nil {
			t.Fatal("ScanBuckets on malformed key framing = nil, want error")
		}

		it, err := s.scanRaw(nil, []byte{0xff}, nil, false)
		if err != nil {
			t.Fatalf("scanRaw(nil, end) = %v", err)
		}
		if err = it.Close(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("viewSnapshot_large_unmapped_checksum_error", func(t *testing.T) {
		var (
			dir = t.TempDir()
			s   = openTestStoreWithOptions(t, dir, Options{VerifyValueChecksum: true})
			key = []byte("large-rec")
			rec = testRecord{ID: 7, Name: "large", Active: true, Payload: bytes.Repeat([]byte{'x'}, 128<<10)}
		)

		if err := s.PutValue(key, &rec); err != nil {
			t.Fatal(err)
		}

		var logPath = filepath.Join(s.live.Load().generation.dir, valueFile)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}

		f, err := os.OpenFile(logPath, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if _, err = f.WriteAt([]byte{0xff}, info.Size()-16); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if err = f.Close(); err != nil {
			t.Fatal(err)
		}

		var reopened = openTestStoreWithOptions(t, dir, Options{VerifyValueChecksum: true})
		var dst testRecord
		if err = reopened.GetValue(key, &dst); !errors.Is(err, valuelog.ErrInvalidRecord) {
			t.Fatalf("GetValue on corrupted large unmapped record = %v, want ErrInvalidRecord", err)
		}
	})

	t.Run("backup_to_readonly_dir", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory permissions")
		}

		var (
			s      = openTestStore(t, t.TempDir())
			dstDir = t.TempDir()
		)

		if err := s.Put([]byte("k"), []byte("v")); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dstDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(dstDir, 0o700)
		})

		if err := s.BackupToDir(dstDir); err == nil {
			t.Fatal("BackupToDir into read-only directory = nil, want error")
		}
	})
}
