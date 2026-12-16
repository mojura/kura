package tree

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"math/rand"
	"runtime"
	"slices"
	"testing"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/valuelog"
)

func Test_Editor_incrementalSize(t *testing.T) {
	var (
		pages      = make(map[uint64]*disk.Page)
		nextOffset = uint64(disk.DataStart)
		root       uint64
		read       = func(offset uint64) (*disk.Page, error) {
			p, ok := pages[offset]
			if !ok {
				return nil, errInvalidNode
			}

			return p, nil
		}
		appendValue = func(_, value []byte) (valuelog.Ref, error) {
			return valuelog.Ref{Offset: 1024, Length: uint32(len(value))}, nil
		}
		assertSizes = func(edit *Editor) {
			t.Helper()
			var walk func(offset uint64)
			walk = func(offset uint64) {
				if offset&dirtyOffset == 0 {
					return
				}

				var n = edit.dirty[offset&^dirtyOffset]
				if want := nodeSize(n.kind, n.cells); n.size != want {
					t.Fatalf("dirty[%d] kind=%d size=%d, want %d", offset&^dirtyOffset, n.kind, n.size, want)
				}

				if n.kind == nodeBranch {
					for _, c := range n.cells {
						walk(c.child)
					}
				}
			}

			walk(edit.root)
		}
		commit = func(edit *Editor) {
			t.Helper()
			assertSizes(edit)
			var (
				encoded []byte
				err     error
			)

			if root, encoded, _, err = edit.Encode(nextOffset, appendValue); err != nil {
				t.Fatal(err)
			}

			for off := 0; off < len(encoded); off += disk.PageSize {
				var p disk.Page
				copy(p[:], encoded[off:off+disk.PageSize])
				pages[nextOffset+uint64(off)] = &p
			}

			nextOffset += uint64(len(encoded))
		}
	)

	var edit = MakeEditor(read, root)
	var key [8]byte
	// Sequential inserts spanning multiple leaf and branch splits.
	for i := range uint64(600) {
		binary.BigEndian.PutUint64(key[:], i)
		var val = bytes.Repeat([]byte{byte(i)}, 24)
		if err := edit.Apply(Mutation{Key: bytes.Clone(key[:]), Value: val}); err != nil {
			t.Fatal(err)
		}
	}

	commit(&edit)

	// Reverse-order overwrites (inline <-> external) and new keys.
	edit.Reset(read, root)
	for i := int(599); i >= 0; i -= 3 {
		binary.BigEndian.PutUint64(key[:], uint64(i))
		var val []byte
		switch i%2 == 0 {
		case true:
			val = bytes.Repeat([]byte{0xaa}, valuelog.InlineLimit+32)
		default:
			val = []byte("short")
		}

		if err := edit.Apply(Mutation{Key: bytes.Clone(key[:]), Value: val}); err != nil {
			t.Fatal(err)
		}
	}

	commit(&edit)

	// Delete leftmost keys to trigger branch slot 0 key clearing and root collapse.
	edit.Reset(read, root)
	for i := range uint64(595) {
		binary.BigEndian.PutUint64(key[:], i)
		if err := edit.Apply(Mutation{Key: bytes.Clone(key[:]), Remove: true}); err != nil {
			t.Fatal(err)
		}
	}

	commit(&edit)
}

func Test_Editor_Reset(t *testing.T) {
	var (
		reused      Editor
		reusedPages = make(map[uint64]*disk.Page)
		freshPages  = make(map[uint64]*disk.Page)
		reusedNext  = uint64(disk.DataStart)
		freshNext   = uint64(disk.DataStart)
		reusedRoot  uint64
		freshRoot   uint64
		appendValue = func(_, value []byte) (valuelog.Ref, error) {
			return valuelog.Ref{Offset: 4096, Length: uint32(len(value))}, nil
		}
		makeReader = func(store map[uint64]*disk.Page) Reader {
			return func(offset uint64) (*disk.Page, error) {
				p, ok := store[offset]
				if !ok {
					return nil, errInvalidNode
				}

				return p, nil
			}
		}
	)

	for batch := range uint64(4) {
		reused.Reset(makeReader(reusedPages), reusedRoot)
		var fresh = MakeEditor(makeReader(freshPages), freshRoot)

		for i := range uint64(150) {
			var key [8]byte
			binary.BigEndian.PutUint64(key[:], batch*150+i)
			var m = Mutation{Key: key[:], Value: bytes.Repeat([]byte{byte(i)}, 16)}
			if err := reused.Apply(m); err != nil {
				t.Fatal(err)
			}

			if err := fresh.Apply(m); err != nil {
				t.Fatal(err)
			}
		}

		var (
			rRoot, fRoot   uint64
			rPages, fPages []byte
			rLog, fLog     bool
			err            error
		)

		if rRoot, rPages, rLog, err = reused.Encode(reusedNext, appendValue); err != nil {
			t.Fatal(err)
		}

		if fRoot, fPages, fLog, err = fresh.Encode(freshNext, appendValue); err != nil {
			t.Fatal(err)
		}

		if rRoot != fRoot || rLog != fLog || !bytes.Equal(rPages, fPages) {
			t.Fatalf("batch %d mismatch: root=(%d,%d) logged=(%t,%t) pagesEqual=%t", batch, rRoot, fRoot, rLog, fLog, bytes.Equal(rPages, fPages))
		}

		for off := 0; off < len(rPages); off += disk.PageSize {
			var rp, fp disk.Page
			copy(rp[:], rPages[off:off+disk.PageSize])
			copy(fp[:], fPages[off:off+disk.PageSize])
			reusedPages[reusedNext+uint64(off)] = &rp
			freshPages[freshNext+uint64(off)] = &fp
		}

		reusedRoot, freshRoot = rRoot, fRoot
		reusedNext += uint64(len(rPages))
		freshNext += uint64(len(fPages))
	}

	reused.Reset(nil, 0)
	if len(reused.dirty) != 0 || len(reused.cells) != 0 || len(reused.packed) != 0 || len(reused.offsets) != 0 || len(reused.retired) != 0 {
		t.Fatalf("Reset did not clear lengths: dirty=%d cells=%d packed=%d offsets=%d retired=%d",
			len(reused.dirty), len(reused.cells), len(reused.packed), len(reused.offsets), len(reused.retired))
	}
}

func Test_packNode_reusedPage(t *testing.T) {
	var tests = []struct {
		name  string
		kind  nodeType
		cells []cell
	}{
		{name: "empty leaf", kind: nodeLeaf},
		{
			name: "leaf",
			kind: nodeLeaf,
			cells: []cell{
				{key: []byte("a"), value: []byte("1")},
				{key: []byte("b"), ref: valuelog.Ref{Offset: 512, Length: valuelog.InlineLimit + 1}},
			},
		},
		{
			name: "branch",
			kind: nodeBranch,
			cells: []cell{
				{child: disk.DataStart},
				{key: []byte("mid"), child: disk.DataStart + disk.PageSize},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(subtest *testing.T) {
			var fresh, dirty disk.Page
			for i := range dirty {
				dirty[i] = 0xff
			}

			if err := packNode(&fresh, tt.kind, tt.cells); err != nil {
				subtest.Fatal(err)
			}

			if err := packNode(&dirty, tt.kind, tt.cells); err != nil {
				subtest.Fatal(err)
			}

			if fresh != dirty {
				subtest.Fatal("packNode on dirty page differs from fresh page")
			}
		})
	}
}

func Test_Editor_RetiredCaptureAndRecycling(t *testing.T) {
	var (
		pages      = make(map[uint64]*disk.Page)
		nextOffset = uint64(disk.DataStart)
		free       []uint64
		root       uint64
		read       Reader = func(offset uint64) (*disk.Page, error) {
			p, ok := pages[offset]
			if !ok {
				return nil, errInvalidNode
			}

			return p, nil
		}
		appendValue = func(_, value []byte) (valuelog.Ref, error) {
			return valuelog.Ref{Offset: 4096, Length: uint32(len(value))}, nil
		}
		collectLive = func(r uint64) map[uint64]struct{} {
			t.Helper()
			var live = make(map[uint64]struct{})
			var walk func(offset uint64)
			walk = func(offset uint64) {
				if offset == 0 {
					return
				}

				if _, seen := live[offset]; seen {
					t.Fatalf("duplicate live page offset %d", offset)
				}
				live[offset] = struct{}{}

				n, err := read.ReadNode(offset)
				if err != nil {
					t.Fatal(err)
				}
				if n.IsBranch() {
					for i := 0; i < n.Count(); i++ {
						child, childErr := n.Child(i, offset)
						if childErr != nil {
							t.Fatal(childErr)
						}
						walk(child)
					}
				}
			}

			walk(r)
			return live
		}
		applyCommit = func(muts []Mutation) (retired []uint64, written []uint64) {
			t.Helper()
			var oldLive = collectLive(root)
			var edit = MakeEditor(read, root)
			for _, m := range muts {
				if err := edit.Apply(m); err != nil {
					t.Fatal(err)
				}
			}

			slices.Sort(free)
			slices.Reverse(free)
			var alloc = disk.MakePageAllocator(free, nextOffset)
			newRoot, offsets, packed, _, err := edit.EncodePages(&alloc, appendValue)
			if err != nil {
				t.Fatal(err)
			}

			retired = slices.Clone(edit.Retired())
			var seen = make(map[uint64]struct{}, len(retired))
			for _, off := range retired {
				if off == 0 || off&dirtyOffset != 0 {
					t.Fatalf("invalid retired offset %d", off)
				}
				if _, dup := seen[off]; dup {
					t.Fatalf("duplicate retired offset %d", off)
				}
				seen[off] = struct{}{}
				if _, wasLive := oldLive[off]; !wasLive {
					t.Fatalf("retired offset %d was not live in previous root", off)
				}
			}

			var used = make(map[uint64]struct{}, len(offsets))
			for i, off := range offsets {
				var p disk.Page
				copy(p[:], packed[i*disk.PageSize:(i+1)*disk.PageSize])
				pages[off] = &p
				if off < nextOffset {
					used[off] = struct{}{}
				}
			}

			var rem = free[:0]
			for _, off := range free {
				if _, ok := used[off]; !ok {
					rem = append(rem, off)
				}
			}

			free = rem
			nextOffset += uint64(len(offsets)-len(used)) * disk.PageSize
			root = newRoot

			var newLive = collectLive(root)
			for _, off := range retired {
				if _, stillLive := newLive[off]; stillLive {
					t.Fatalf("retired offset %d remained live in new root %d", off, root)
				}
			}

			for off := range oldLive {
				_, inNew := newLive[off]
				_, inRet := seen[off]
				if !inNew && !inRet {
					t.Fatalf("unreachable old page %d was missed by Retired()", off)
				}
			}

			free = append(free, retired...)
			return retired, slices.Clone(offsets)
		}
	)

	// 1. Initial insert from empty root retires nothing.
	var k1 = bytes.Repeat([]byte{'a'}, MaxKeySize)
	var k2 = bytes.Repeat([]byte{'b'}, MaxKeySize)
	var k3 = bytes.Repeat([]byte{'c'}, MaxKeySize)
	var val = bytes.Repeat([]byte{1}, valuelog.InlineLimit)

	retired, written := applyCommit([]Mutation{{Key: k1, Value: val}})
	if len(retired) != 0 || len(written) != 1 || written[0] != disk.DataStart {
		t.Fatalf("initial commit retired=%v written=%v", retired, written)
	}

	// 2. No-op delete retires nothing.
	retired, written = applyCommit([]Mutation{{Key: []byte("missing"), Remove: true}})
	if len(retired) != 0 || len(written) != 0 {
		t.Fatalf("no-op delete retired=%v written=%v", retired, written)
	}

	// 3. Overwrite replaces the single leaf page.
	retired, _ = applyCommit([]Mutation{{Key: k1, Value: bytes.Repeat([]byte{2}, valuelog.InlineLimit)}})
	if !slices.Equal(retired, []uint64{disk.DataStart}) {
		t.Fatalf("overwrite retired = %v, want [%d]", retired, disk.DataStart)
	}

	// 4. Split leaf and create branch root (reuses disk.DataStart for one leaf!).
	retired, _ = applyCommit([]Mutation{
		{Key: k2, Value: val},
		{Key: k3, Value: val},
	})
	if len(retired) != 1 {
		t.Fatalf("split commit retired = %v, want 1 page", retired)
	}

	// 5. Delete k2 so right leaf shrinks to [k3], then delete k1 for a pure 0-write root collapse.
	retired, written = applyCommit([]Mutation{{Key: k2, Remove: true}})
	if len(written) == 0 || len(retired) == 0 {
		t.Fatalf("shrink commit retired=%v written=%v", retired, written)
	}

	var rootBeforeCollapse = root
	retired, written = applyCommit([]Mutation{{Key: k1, Remove: true}})
	if len(written) != 0 || len(retired) != 2 || !slices.Contains(retired, rootBeforeCollapse) {
		t.Fatalf("root collapse retired=%v written=%v, want root %d + emptied leaf retired and 0 written", retired, written, rootBeforeCollapse)
	}

	// 6. Delete final key k3 -> root=0, all live pages retired.
	var lastLeaf = root
	retired, written = applyCommit([]Mutation{{Key: k3, Remove: true}})
	if root != 0 || len(written) != 0 || !slices.Equal(retired, []uint64{lastLeaf}) {
		t.Fatalf("empty collapse root=%d retired=%v written=%v", root, retired, written)
	}

	// 7. Randomized churn with splits, updates, deletes, and active recycling.
	var rng = rand.New(rand.NewSource(7))
	var pool = make([][]byte, 300)
	for i := range pool {
		var prefix [4]byte
		binary.BigEndian.PutUint32(prefix[:], uint32(i))
		pool[i] = append(prefix[:], bytes.Repeat([]byte{'x'}, 120)...)
	}

	for round := range 40 {
		var batch = make([]Mutation, 0, 32)
		for range 32 {
			var key = pool[rng.Intn(len(pool))]
			switch rng.Intn(3) == 0 {
			case true:
				batch = append(batch, Mutation{Key: key, Remove: true})
			default:
				batch = append(batch, Mutation{Key: key, Value: bytes.Repeat([]byte{byte(round)}, 24)})
			}
		}

		applyCommit(batch)
	}
}

func Test_Editor_ApplySorted(t *testing.T) {
	var newEnv = func() (read Reader, root *uint64, pages map[uint64]*disk.Page, nextOffset *uint64, commit func(*Editor, func(uint64))) {
		pages = make(map[uint64]*disk.Page)
		var r uint64
		var next uint64 = disk.DataStart
		root = &r
		nextOffset = &next
		read = func(offset uint64) (*disk.Page, error) {
			p, ok := pages[offset]
			if !ok {
				return nil, errInvalidNode
			}

			return p, nil
		}
		var appendValue = func(_, value []byte) (valuelog.Ref, error) {
			return valuelog.Ref{Offset: 8192, Length: uint32(len(value))}, nil
		}
		commit = func(edit *Editor, checkRetired func(uint64)) {
			t.Helper()
			var alloc = disk.MakePageAllocator(nil, next)
			newRoot, offsets, packed, _, err := edit.EncodePages(&alloc, appendValue)
			if err != nil {
				t.Fatal(err)
			}

			for i, off := range offsets {
				var p disk.Page
				copy(p[:], packed[i*disk.PageSize:(i+1)*disk.PageSize])
				pages[off] = &p
			}

			if n := len(offsets); n > 0 {
				next = offsets[n-1] + disk.PageSize
			}
			r = newRoot
			if checkRetired != nil {
				checkRetired(newRoot)
			}
		}

		return read, root, pages, nextOffset, commit
	}

	var scanAll = func(read Reader, root uint64) (out []string) {
		t.Helper()
		var it, err = MakeIterator(read, root, nil)
		if err != nil {
			t.Fatal(err)
		}

		for {
			var entry, found, nextErr = it.Next()
			if nextErr != nil {
				t.Fatal(nextErr)
			}
			if !found {
				return out
			}

			out = append(out, string(entry.Key)+"="+string(entry.Value))
		}
	}

	var collectLive = func(read Reader, r uint64) (live map[uint64]struct{}) {
		t.Helper()
		live = make(map[uint64]struct{})
		var walk func(uint64)
		walk = func(off uint64) {
			if off == 0 {
				return
			}
			live[off] = struct{}{}
			n, err := read.ReadNode(off)
			if err != nil {
				t.Fatal(err)
			}
			if n.IsBranch() {
				for i := 0; i < n.Count(); i++ {
					child, childErr := n.Child(i, off)
					if childErr != nil {
						t.Fatal(childErr)
					}
					walk(child)
				}
			}
		}

		walk(r)
		return live
	}

	var (
		readA, rootA, _, _, commitA = newEnv()
		readB, rootB, _, _, commitB = newEnv()
		applyPair                   = func(unsorted []Mutation) {
			t.Helper()
			var oldLiveB = collectLive(readB, *rootB)

			var edA = MakeEditor(readA, *rootA)
			for _, m := range unsorted {
				if err := edA.Apply(m); err != nil {
					t.Fatal(err)
				}
			}

			commitA(&edA, nil)

			var sorted = slices.Clone(unsorted)
			slices.SortStableFunc(sorted, func(a, b Mutation) int {
				return bytes.Compare(a.Key, b.Key)
			})

			var edB = MakeEditor(readB, *rootB)
			if err := edB.ApplySorted(sorted); err != nil {
				t.Fatal(err)
			}
			var retired = slices.Clone(edB.Retired())
			commitB(&edB, func(newRoot uint64) {
				var newLive = collectLive(readB, newRoot)
				var seen = make(map[uint64]struct{}, len(retired))
				for _, off := range retired {
					if _, dup := seen[off]; dup {
						t.Fatalf("duplicate retired offset %d", off)
					}
					seen[off] = struct{}{}
					if _, wasLive := oldLiveB[off]; !wasLive {
						t.Fatalf("retired offset %d was not previously live", off)
					}
					if _, stillLive := newLive[off]; stillLive {
						t.Fatalf("retired offset %d still live", off)
					}
				}

				for off := range oldLiveB {
					if _, inNew := newLive[off]; !inNew {
						if _, inRet := seen[off]; !inRet {
							t.Fatalf("missed retired offset %d", off)
						}
					}
				}
			})

			var gotA = scanAll(readA, *rootA)
			var gotB = scanAll(readB, *rootB)
			if !slices.Equal(gotA, gotB) {
				t.Fatalf("Apply vs ApplySorted mismatch: got %d entries, want %d", len(gotB), len(gotA))
			}
		}
	)

	// Round 1: initial bulk insert causing multi-way splits + duplicate operations.
	var batch1 = make([]Mutation, 0, 500)
	for i := range 360 {
		var key = make([]byte, 120)
		binary.BigEndian.PutUint32(key, uint32(i*3))
		batch1 = append(batch1, Mutation{Key: key, Value: []byte{byte(i)}})
	}
	// Duplicates: Put+Put, Put+Delete, Delete+Put, Delete missing.
	var kDup0 = make([]byte, 120)
	binary.BigEndian.PutUint32(kDup0, 0)
	var kDup1 = make([]byte, 120)
	binary.BigEndian.PutUint32(kDup1, 3)
	var kDup2 = make([]byte, 120)
	binary.BigEndian.PutUint32(kDup2, 6)
	var kMissing = make([]byte, 120)
	binary.BigEndian.PutUint32(kMissing, 999999)
	batch1 = append(batch1,
		Mutation{Key: kDup0, Value: []byte("dup-final")},
		Mutation{Key: kDup1, Remove: true},
		Mutation{Key: kDup2, Remove: true},
		Mutation{Key: kDup2, Value: []byte("resurrected")},
		Mutation{Key: kMissing, Remove: true},
	)
	applyPair(batch1)

	// Confirm the tree has >= 8 children at root so subsequent >=256 batches exercise applySortedParallel.
	rootNode, err := readB.ReadNode(*rootB)
	if err != nil {
		t.Fatal(err)
	}
	if !rootNode.IsBranch() || rootNode.Count() < maxEditWorkers*2 {
		t.Fatalf("expected branch root with >= %d children to exercise parallel path, got branch=%t count=%d",
			maxEditWorkers*2, rootNode.IsBranch(), rootNode.Count())
	}

	// Rounds 2..6: randomized batches >= 256 ops hitting parallel subtree editing + multi-page splits/deletes.
	var rng = rand.New(rand.NewSource(42))
	for round := range 5 {
		var batch = make([]Mutation, 0, 320)
		for range 320 {
			var idx = rng.Intn(500)
			var key = make([]byte, 120)
			binary.BigEndian.PutUint32(key, uint32(idx*3))
			switch rng.Intn(4) == 0 {
			case true:
				batch = append(batch, Mutation{Key: key, Remove: true})
			default:
				batch = append(batch, Mutation{Key: key, Value: []byte{byte(round + 10), byte(idx)}})
			}
		}

		applyPair(batch)
	}

	// Final round: delete all remaining keys in one ApplySorted batch -> collapse root to 0.
	var clearBatch []Mutation
	for i := range 500 {
		var key = make([]byte, 120)
		binary.BigEndian.PutUint32(key, uint32(i*3))
		clearBatch = append(clearBatch, Mutation{Key: key, Remove: true})
	}

	applyPair(clearBatch)
	if *rootB != 0 {
		t.Fatalf("expected empty root after clearing all keys, got %d", *rootB)
	}

	// Regression: 23 cells of 355 B have total size 8173 <= 2*nodeCapacity+nodeHeaderSize (8184),
	// yet neither 11 nor 12 cells fit in a 2-way split and must fall through to a 3-way split.
	var unsplitBatch = make([]Mutation, 23)
	for i := range unsplitBatch {
		var key = make([]byte, 300)
		binary.BigEndian.PutUint32(key, uint32(i+1))
		unsplitBatch[i] = Mutation{Key: key, Value: make([]byte, 46)}
	}

	applyPair(unsplitBatch)
}

func Test_Editor_PreWrittenRef(t *testing.T) {
	var (
		pages = make(map[uint64]*disk.Page)
		read  = Reader(func(offset uint64) (*disk.Page, error) {
			p, ok := pages[offset]
			if !ok {
				return nil, errInvalidNode
			}
			return p, nil
		})
		nextOffset uint64 = disk.DataStart
		wantRef           = valuelog.Ref{Offset: 1234, Length: valuelog.InlineLimit + 100}
		appends    int
	)

	var appendValue = func(k, v []byte) (valuelog.Ref, error) {
		appends++
		return valuelog.Ref{Offset: 9999, Length: uint32(len(v))}, nil
	}

	var edit = MakeEditor(read, 0)
	if err := edit.Apply(Mutation{Key: []byte("blob"), Ref: wantRef, HasRef: true}); err != nil {
		t.Fatal(err)
	}

	root, encoded, logged, err := edit.Encode(nextOffset, appendValue)
	if err != nil {
		t.Fatal(err)
	}
	if !logged {
		t.Fatal("Encode returned logged=false for pre-written Ref, want true")
	}
	if appends != 0 {
		t.Fatalf("appendValue called %d times for pre-written Ref, want 0", appends)
	}

	for off := nextOffset; len(encoded) > 0; off += disk.PageSize {
		var p disk.Page
		copy(p[:], encoded[:disk.PageSize])
		pages[off] = &p
		encoded = encoded[disk.PageSize:]
	}

	entry, found, err := read.Get(root, []byte("blob"))
	if err != nil || !found {
		t.Fatalf("Get(blob) = (%+v, %t, %v)", entry, found, err)
	}
	if entry.Ref != wantRef || len(entry.Value) != 0 {
		t.Fatalf("entry = %+v, want Ref=%+v and empty Value", entry, wantRef)
	}

	// Reject invalid pre-written Ref with length <= InlineLimit.
	edit.Reset(read, root)
	if err = edit.Apply(Mutation{Key: []byte("bad"), Ref: valuelog.Ref{Offset: 10, Length: valuelog.InlineLimit}, HasRef: true}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = edit.Encode(nextOffset+disk.PageSize, appendValue); !errors.Is(err, errInvalidNode) {
		t.Fatalf("Encode with invalid Ref returned %v, want errInvalidNode", err)
	}
}

func Test_Editor_editBranchSorted(t *testing.T) {
	var (
		pages      = make(map[uint64]*disk.Page)
		nextOffset = uint64(disk.DataStart)
		root       uint64
		read       Reader = func(offset uint64) (*disk.Page, error) {
			var p, ok = pages[offset]
			if !ok {
				return nil, errInvalidNode
			}

			return p, nil
		}
		appendValue = func(_, value []byte) (valuelog.Ref, error) {
			return valuelog.Ref{Offset: 1024, Length: uint32(len(value))}, nil
		}
		makeKey = func(id uint32) []byte {
			var key = make([]byte, 300)
			binary.BigEndian.PutUint32(key, id)
			return key
		}
		expected = make(map[uint32]byte)
	)

	var applyAndVerify = func(muts []Mutation) {
		t.Helper()
		var edit = MakeEditor(read, root)
		if err := edit.ApplySorted(muts); err != nil {
			t.Fatalf("ApplySorted() error = %v", err)
		}

		for _, m := range muts {
			var id = binary.BigEndian.Uint32(m.Key)
			switch m.Remove {
			case true:
				delete(expected, id)
			default:
				expected[id] = m.Value[0]
			}
		}

		var alloc = disk.MakePageAllocator(nil, nextOffset)
		var newRoot, offsets, packed, _, err = edit.EncodePages(&alloc, appendValue)
		if err != nil {
			t.Fatalf("EncodePages() error = %v", err)
		}

		for i, off := range offsets {
			var p disk.Page
			copy(p[:], packed[i*disk.PageSize:(i+1)*disk.PageSize])
			pages[off] = &p
		}

		if len(offsets) > 0 {
			nextOffset = offsets[len(offsets)-1] + disk.PageSize
		}

		root = newRoot

		var it Iterator
		if it, err = MakeIterator(read, root, nil); err != nil {
			t.Fatalf("MakeIterator() error = %v", err)
		}

		var gotCount int
		for {
			var entry, found, nextErr = it.Next()
			if nextErr != nil {
				t.Fatalf("Next() error = %v", nextErr)
			}
			if !found {
				break
			}

			var id = binary.BigEndian.Uint32(entry.Key)
			var wantVal, ok = expected[id]
			if !ok || len(entry.Value) == 0 || entry.Value[0] != wantVal {
				t.Fatalf("unexpected entry id=%d val=%v want=%d ok=%t", id, entry.Value, wantVal, ok)
			}

			gotCount++
		}

		if gotCount != len(expected) {
			t.Fatalf("iterator count = %d, want %d", gotCount, len(expected))
		}
	}

	// Build a 3-level tree whose root has 2 children (< maxEditWorkers*2) so all
	// subsequent ApplySorted calls execute sequentially via editBranchSorted.
	var initial = make([]Mutation, 150)
	for i := range initial {
		var id = uint32((i + 1) * 100)
		initial[i] = Mutation{Key: makeKey(id), Value: bytes.Repeat([]byte{byte(i + 1)}, 50)}
	}

	applyAndVerify(initial)

	var rootNode, err = read.ReadNode(root)
	if err != nil {
		t.Fatal(err)
	}
	if !rootNode.IsBranch() || rootNode.Count() != 2 {
		t.Fatalf("initial root branch=%t count=%d, want branch with 2 children", rootNode.IsBranch(), rootNode.Count())
	}

	// Inspect the first child branch fence so we can target exact fence matches and
	// delete entire leaves cleanly.
	var child0Off uint64
	if child0Off, err = rootNode.Child(0, root); err != nil {
		t.Fatal(err)
	}

	var child0 Node
	if child0, err = read.ReadNode(child0Off); err != nil {
		t.Fatal(err)
	}

	var c1, c2 cell
	if c1, err = child0.cell(1); err != nil {
		t.Fatal(err)
	}

	if c2, err = child0.cell(2); err != nil {
		t.Fatal(err)
	}

	var (
		fence1 = binary.BigEndian.Uint32(c1.key)
		fence2 = binary.BigEndian.Uint32(c2.key)
	)

	var rootFenceCell cell
	if rootFenceCell, err = rootNode.cell(1); err != nil {
		t.Fatal(err)
	}

	var rootFence = binary.BigEndian.Uint32(rootFenceCell.key)

	// Step 1: single splits (cExtra == 0) in middle (insertCell) and tail (appendCell),
	// exact fence overwrite, and no-op delete (!childChanged).
	var step1 []Mutation
	for id := uint32(1); id <= 15; id++ {
		step1 = append(step1, Mutation{Key: makeKey(id), Value: bytes.Repeat([]byte{0x11}, 50)})
	}

	step1 = append(step1, Mutation{Key: makeKey(fence1 + 55), Remove: true})
	step1 = append(step1, Mutation{Key: makeKey(rootFence), Value: bytes.Repeat([]byte{0x22}, 50)})
	for id := uint32(20000); id <= 20014; id++ {
		step1 = append(step1, Mutation{Key: makeKey(id), Value: bytes.Repeat([]byte{0x33}, 50)})
	}

	applyAndVerify(step1)

	// Step 2: multi-split (cExtra > 0) forcing slice growth (needed > cap(n.cells))
	// on the rightmost branch, plus child deletion at slot 0 (fence shift).
	var step2 []Mutation
	for id := uint32(1); id < fence1; id++ {
		if _, ok := expected[id]; ok {
			step2 = append(step2, Mutation{Key: makeKey(id), Remove: true})
		}
	}

	for id := uint32(50000); id <= 50044; id++ {
		step2 = append(step2, Mutation{Key: makeKey(id), Value: bytes.Repeat([]byte{0x44}, 50)})
	}

	applyAndVerify(step2)

	// Step 3: delete two consecutive leaves in child 0 (including new slot 0) while
	// multi-splitting a later leaf in child 0 so needed <= cap(n.cells).
	var step3 []Mutation
	for id := fence1; id < fence2+500; id++ {
		if _, ok := expected[id]; ok {
			step3 = append(step3, Mutation{Key: makeKey(id), Remove: true})
		}
	}

	for id := fence2 + 601; id <= fence2+625; id++ {
		step3 = append(step3, Mutation{Key: makeKey(id), Value: bytes.Repeat([]byte{0x55}, 50)})
	}

	applyAndVerify(step3)

	// Step 4: delete all remaining keys under root's slot 0 branch -> root collapses
	// via finishRootSorted to its single remaining child.
	var step4 []Mutation
	var ids = make([]uint32, 0, len(expected))
	for id := range expected {
		if id < rootFence {
			ids = append(ids, id)
		}
	}

	slices.Sort(ids)
	for _, id := range ids {
		step4 = append(step4, Mutation{Key: makeKey(id), Remove: true})
	}

	applyAndVerify(step4)
}

func Test_Editor_buildRootBranches(t *testing.T) {
	var (
		pages       = make(map[uint64]*disk.Page)
		appendValue = func(_, value []byte) (valuelog.Ref, error) {
			return valuelog.Ref{Offset: 1024, Length: uint32(len(value))}, nil
		}
		read Reader = func(offset uint64) (*disk.Page, error) {
			var p, ok = pages[offset]
			if !ok {
				return nil, errInvalidNode
			}

			return p, nil
		}
	)

	// 100 entries with 1000B keys create ~34 leaves -> ~9 level-1 branches ->
	// ~3 level-2 branches -> 1 level-3 root branch in a single ApplySorted batch.
	var muts = make([]Mutation, 100)
	for i := range muts {
		var key = make([]byte, 1000)
		binary.BigEndian.PutUint32(key, uint32(i+1))
		muts[i] = Mutation{Key: key, Value: bytes.Repeat([]byte{byte(i)}, valuelog.InlineLimit)}
	}

	var edit = MakeEditor(read, 0)
	if err := edit.ApplySorted(muts); err != nil {
		t.Fatalf("ApplySorted() error = %v", err)
	}

	var root, encoded, _, err = edit.Encode(disk.DataStart, appendValue)
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}

	for off := 0; off < len(encoded); off += disk.PageSize {
		var p disk.Page
		copy(p[:], encoded[off:off+disk.PageSize])
		pages[disk.DataStart+uint64(off)] = &p
	}

	var (
		depth = 1
		cur   = root
	)

	for {
		var n Node
		if n, err = read.ReadNode(cur); err != nil {
			t.Fatal(err)
		}
		if !n.IsBranch() {
			break
		}

		depth++
		if cur, err = n.Child(0, cur); err != nil {
			t.Fatal(err)
		}
	}

	if depth < 3 {
		t.Fatalf("tree depth = %d, want >= 3", depth)
	}

	var it Iterator
	if it, err = MakeIterator(read, root, nil); err != nil {
		t.Fatal(err)
	}

	for i, m := range muts {
		var entry, found, nextErr = it.Next()
		if nextErr != nil || !found || !bytes.Equal(entry.Key, m.Key) || !bytes.Equal(entry.Value, m.Value) {
			t.Fatalf("entry %d = (%x, %t, %v)", i, entry.Key, found, nextErr)
		}
	}
}

func Test_Editor_packPlannedParallel(t *testing.T) {
	if runtime.GOMAXPROCS(0) < 2 {
		var prev = runtime.GOMAXPROCS(2)
		defer runtime.GOMAXPROCS(prev)
	}

	var (
		pages       = make(map[uint64]*disk.Page)
		appendValue = func(_, value []byte) (valuelog.Ref, error) {
			return valuelog.Ref{Offset: 1024, Length: uint32(len(value))}, nil
		}
		read Reader = func(offset uint64) (*disk.Page, error) {
			var p, ok = pages[offset]
			if !ok {
				return nil, errInvalidNode
			}

			return p, nil
		}
	)

	// 240 entries with 1000B keys yield ~80 leaves + branches (>= parallelPackMin=64).
	var muts = make([]Mutation, 240)
	for i := range muts {
		var key = make([]byte, 1000)
		binary.BigEndian.PutUint32(key, uint32(i+1))
		muts[i] = Mutation{Key: key, Value: bytes.Repeat([]byte{byte(i)}, valuelog.InlineLimit)}
	}

	var edit = MakeEditor(read, 0)
	if err := edit.ApplySorted(muts); err != nil {
		t.Fatalf("ApplySorted() error = %v", err)
	}

	var alloc = disk.MakePageAllocator(nil, disk.DataStart)
	var root, offsets, _, err = edit.PlanPages(&alloc, appendValue)
	if err != nil {
		t.Fatalf("PlanPages() error = %v", err)
	}

	if len(edit.tasks) < parallelPackMin {
		t.Fatalf("planned task count = %d, want >= %d", len(edit.tasks), parallelPackMin)
	}

	var packed []byte
	if packed, err = edit.PackPages(); err != nil {
		t.Fatalf("PackPages() error = %v", err)
	}

	for i, off := range offsets {
		var p disk.Page
		copy(p[:], packed[i*disk.PageSize:(i+1)*disk.PageSize])
		pages[off] = &p
	}

	var got, found, getErr = read.Get(root, muts[len(muts)-1].Key)
	if getErr != nil || !found || !bytes.Equal(got.Value, muts[len(muts)-1].Value) {
		t.Fatalf("Get(last) = (%+v, %t, %v)", got, found, getErr)
	}

	// Parallel worker error path: corrupt a planned dirty node after PlanPages.
	var task = edit.tasks[len(edit.tasks)-1]
	var owner = edit.ownerFor(dirtyOffset | uint64(task.subID)<<dirtySubShift)
	owner.dirty[task.dirtyIdx].size = disk.PageSize + 1
	if _, err = edit.PackPages(); !errors.Is(err, errNodeTooLarge) {
		t.Fatalf("parallel PackPages() with corrupt node error = %v, want %v", err, errNodeTooLarge)
	}

	// Sequential packPlanned error path (< parallelPackMin).
	edit.Reset(read, 0)
	if err = edit.Apply(Mutation{Key: []byte("a"), Value: []byte("1")}); err != nil {
		t.Fatal(err)
	}

	var seqAlloc = disk.MakePageAllocator(nil, disk.DataStart)
	if _, _, _, err = edit.PlanPages(&seqAlloc, appendValue); err != nil {
		t.Fatal(err)
	}

	edit.dirty[0].size = disk.PageSize + 1
	if _, err = edit.PackPages(); !errors.Is(err, errNodeTooLarge) {
		t.Fatalf("sequential PackPages() with corrupt node error = %v, want %v", err, errNodeTooLarge)
	}
}

func Test_Editor_applySortedParallelEdgeCases(t *testing.T) {
	if runtime.GOMAXPROCS(0) < 2 {
		var prev = runtime.GOMAXPROCS(2)
		defer runtime.GOMAXPROCS(prev)
	}

	var (
		pages      = make(map[uint64]*disk.Page)
		nextOffset = uint64(disk.DataStart)
		root       uint64
		read       Reader = func(offset uint64) (*disk.Page, error) {
			var p, ok = pages[offset]
			if !ok {
				return nil, errInvalidNode
			}

			return p, nil
		}
		appendValue = func(_, value []byte) (valuelog.Ref, error) {
			return valuelog.Ref{Offset: 1024, Length: uint32(len(value))}, nil
		}
		makeKey = func(id uint32) []byte {
			var key = make([]byte, 120)
			binary.BigEndian.PutUint32(key, id)
			return key
		}
		commit = func(edit *Editor) {
			t.Helper()
			var alloc = disk.MakePageAllocator(nil, nextOffset)
			var newRoot, offsets, packed, _, err = edit.EncodePages(&alloc, appendValue)
			if err != nil {
				t.Fatal(err)
			}

			for i, off := range offsets {
				var p disk.Page
				copy(p[:], packed[i*disk.PageSize:(i+1)*disk.PageSize])
				pages[off] = &p
			}

			if len(offsets) > 0 {
				nextOffset = offsets[len(offsets)-1] + disk.PageSize
			}

			root = newRoot
		}
	)

	// Empty ApplySorted is a no-op.
	var edit = MakeEditor(read, 0)
	if err := edit.ApplySorted(nil); err != nil {
		t.Fatalf("ApplySorted(nil) error = %v", err)
	}

	// Build a single leaf with 1 key and pass >= 256 muts (hits n.kind != nodeBranch fallback).
	var singleLeafMuts = make([]Mutation, 360)
	for i := range singleLeafMuts {
		singleLeafMuts[i] = Mutation{Key: makeKey(uint32(i + 1)), Value: bytes.Repeat([]byte{byte(i)}, 40)}
	}

	// Start with 1 leaf so root is a leaf, then ApplySorted(>=256) hits fallback.
	if err := edit.Apply(Mutation{Key: makeKey(1), Value: []byte{1}}); err != nil {
		t.Fatal(err)
	}

	commit(&edit)

	edit.Reset(read, root)
	if err := edit.ApplySorted(singleLeafMuts); err != nil {
		t.Fatal(err)
	}

	commit(&edit)

	// Confirm root is a branch with >= 8 children.
	var rootNode, err = read.ReadNode(root)
	if err != nil {
		t.Fatal(err)
	}
	if !rootNode.IsBranch() || rootNode.Count() < maxEditWorkers*2 {
		t.Fatalf("expected >= %d children, got branch=%t count=%d", maxEditWorkers*2, rootNode.IsBranch(), rootNode.Count())
	}

	// 1. All no-op deletes >= 256 across >= 8 children (!changed in applySortedParallel).
	var noopMuts = make([]Mutation, 260)
	for i := range noopMuts {
		noopMuts[i] = Mutation{Key: makeKey(uint32(i*1000 + 500000)), Remove: true}
	}

	edit.Reset(read, root)
	if err = edit.ApplySorted(noopMuts); err != nil {
		t.Fatal(err)
	}
	if len(edit.Retired()) != 0 {
		t.Fatalf("no-op parallel batch retired %d pages, want 0", len(edit.Retired()))
	}

	// 2. >= 256 muts all targeting child 0 (< maxEditWorkers*2 branchTasks fallback).
	var singleChildMuts = make([]Mutation, 260)
	for i := range singleChildMuts {
		singleChildMuts[i] = Mutation{Key: append([]byte{0, 0, 0, 0}, makeKey(uint32(i + 1))[:10]...), Remove: true}
	}

	edit.Reset(read, root)
	if err = edit.ApplySorted(singleChildMuts); err != nil {
		t.Fatal(err)
	}

	// 3. >= 256 muts when a root child is already dirty (c.child&dirtyOffset != 0 fallback).
	edit.Reset(read, root)
	if err = edit.Apply(Mutation{Key: makeKey(1), Value: []byte{99}}); err != nil {
		t.Fatal(err)
	}
	if err = edit.ApplySorted(noopMuts); err != nil {
		t.Fatal(err)
	}

	// 4. Parallel batch with HasRef (preLogged), mixed no-op tasks, single-mut tasks,
	// untouched children during structural rebuild, and sub-editor reuse across Reset.
	var mixedMuts = make([]Mutation, 0, 380)
	for i := 1; i <= 360; i++ {
		switch {
		case i%40 == 0:
			mixedMuts = append(mixedMuts, Mutation{
				Key:    makeKey(uint32(i)),
				Ref:    valuelog.Ref{Offset: uint64(i) * 128, Length: valuelog.InlineLimit + 10},
				HasRef: true,
			})
		case i%15 == 0:
			mixedMuts = append(mixedMuts, Mutation{Key: makeKey(uint32(i + 100000)), Remove: true})
		default:
			mixedMuts = append(mixedMuts, Mutation{Key: makeKey(uint32(i)), Value: bytes.Repeat([]byte{byte(i)}, 40)})
		}
	}

	slices.SortStableFunc(mixedMuts, func(a, b Mutation) int {
		return bytes.Compare(a.Key, b.Key)
	})

	edit.Reset(read, root)
	if err = edit.ApplySorted(mixedMuts); err != nil {
		t.Fatal(err)
	}
	if !edit.preLogged {
		t.Fatal("expected preLogged=true from parallel HasRef mutation")
	}

	commit(&edit)

	// Re-run a second parallel batch on the same Editor (exercises Reset subs & ensureSubs reuse).
	var deleteAll = make([]Mutation, 360)
	for i := range deleteAll {
		deleteAll[i] = Mutation{Key: makeKey(uint32(i + 1)), Remove: true}
	}

	// Worker error propagation in applySortedParallel: corrupt child 0 on read.
	var child0Off, childErr = func() (uint64, error) {
		var rn, rErr = read.ReadNode(root)
		if rErr != nil {
			return 0, rErr
		}

		return rn.Child(0, root)
	}()
	if childErr != nil {
		t.Fatal(childErr)
	}

	var corruptErr = errors.New("corrupt child")
	var badRead Reader = func(offset uint64) (*disk.Page, error) {
		if offset == child0Off {
			return nil, corruptErr
		}

		return read(offset)
	}

	edit.Reset(badRead, root)
	if err = edit.ApplySorted(deleteAll); !errors.Is(err, corruptErr) {
		t.Fatalf("parallel worker error = %v, want %v", err, corruptErr)
	}

	// Delete all remaining keys in parallel -> root collapses to 0.
	edit.Reset(read, root)
	if err = edit.ApplySorted(deleteAll); err != nil {
		t.Fatal(err)
	}
	if edit.root != 0 {
		t.Fatalf("expected root=0 after parallel full delete, got %d", edit.root)
	}
}

func Test_Editor_errorPaths(t *testing.T) {
	// 1. Cyclic branch tree hits maxTreeDepth in Apply and ApplySorted,
	// and read error on root hits applySortedParallel/load error.
	const (
		pageA = disk.DataStart
		pageB = disk.DataStart + disk.PageSize
	)

	var pA, pB disk.Page
	packTestNode(t, &pA, nodeBranch, []cell{{child: pageB}})
	packTestNode(t, &pB, nodeBranch, []cell{{child: pageA}})

	var cycleRead Reader = func(offset uint64) (*disk.Page, error) {
		switch offset {
		case pageA:
			return &pA, nil
		case pageB:
			return &pB, nil
		default:
			return nil, errInvalidNode
		}
	}

	var edit = MakeEditor(cycleRead, pageA)
	if err := edit.Apply(Mutation{Key: []byte("k"), Value: []byte("v")}); !errors.Is(err, errInvalidNode) {
		t.Fatalf("Apply on cycle = %v, want %v", err, errInvalidNode)
	}

	edit.Reset(cycleRead, pageA)
	if err := edit.ApplySorted([]Mutation{{Key: []byte("k"), Value: []byte("v")}}); !errors.Is(err, errInvalidNode) {
		t.Fatalf("ApplySorted on cycle = %v, want %v", err, errInvalidNode)
	}

	var missingErr = errors.New("missing page")
	var missingRead Reader = func(uint64) (*disk.Page, error) {
		return nil, missingErr
	}

	var many = make([]Mutation, parallelEditMin)
	for i := range many {
		many[i] = Mutation{Key: []byte{byte(i)}, Value: []byte("v")}
	}

	edit.Reset(missingRead, pageA)
	if err := edit.ApplySorted(many); !errors.Is(err, missingErr) {
		t.Fatalf("ApplySorted parallel on read error = %v, want %v", err, missingErr)
	}

	// 2. load decodeCells error (valid header, corrupt cell offset).
	var badCellPage disk.Page
	packTestNode(t, &badCellPage, nodeLeaf, []cell{{key: []byte("a"), value: []byte("1")}})
	binary.LittleEndian.PutUint16(badCellPage[nodeHeaderSize+hintSize:], nodeHeaderSize)

	edit.Reset(func(uint64) (*disk.Page, error) { return &badCellPage, nil }, pageA)
	if err := edit.Apply(Mutation{Key: []byte("b"), Value: []byte("2")}); !errors.Is(err, errInvalidNode) {
		t.Fatalf("Apply on corrupt cell = %v, want %v", err, errInvalidNode)
	}

	// 3. Multi-way branch split in finishEdited (chunk.kind == nodeBranch & tail.kind == nodeBranch).
	edit.Reset(nil, 0)
	var branchCells = make([]cell, 12)
	var branchSize = nodeHeaderSize
	for i := range branchCells {
		var k []byte
		if i > 0 {
			k = make([]byte, 1000)
			binary.BigEndian.PutUint32(k, uint32(i))
		}

		branchCells[i] = cell{key: k, child: disk.DataStart + uint64(i)*disk.PageSize}
		branchSize += branchCells[i].size(nodeBranch)
	}

	var left, right, extraCount, finishErr = edit.finishEdited(0, editedNode{
		kind:  nodeBranch,
		cells: branchCells,
		size:  branchSize,
	})
	if finishErr != nil {
		t.Fatalf("finishEdited(oversized branch) error = %v", finishErr)
	}
	if left.child == 0 || right.child == 0 || extraCount < 1 {
		t.Fatalf("expected multi-way branch split, got left=%+v right=%+v extraCount=%d", left, right, extraCount)
	}

	// 4. finishEdited single cell larger than PageSize -> errNodeTooLarge.
	if _, _, _, err := edit.finishEdited(0, editedNode{
		kind:  nodeLeaf,
		cells: []cell{{key: make([]byte, disk.PageSize)}},
		size:  disk.PageSize + 100,
	}); !errors.Is(err, errNodeTooLarge) {
		t.Fatalf("finishEdited(single oversized cell) = %v, want %v", err, errNodeTooLarge)
	}

	// 5. flatten errors: appendValue error, invalid alloc offset, invalid child offset.
	var failAppend = errors.New("append failed")
	edit.Reset(nil, 0)
	if err := edit.Apply(Mutation{Key: []byte("big"), Value: make([]byte, valuelog.InlineLimit+1)}); err != nil {
		t.Fatal(err)
	}

	if _, _, _, _, err := edit.EncodePages(&disk.PageAllocator{}, func([]byte, []byte) (valuelog.Ref, error) {
		return valuelog.Ref{}, failAppend
	}); !errors.Is(err, failAppend) {
		t.Fatalf("EncodePages appendValue error = %v, want %v", err, failAppend)
	}

	edit.Reset(nil, 0)
	if err := edit.Apply(Mutation{Key: []byte("ok"), Value: []byte("v")}); err != nil {
		t.Fatal(err)
	}

	var badAlloc = disk.MakePageAllocator(nil, math.MaxInt64)
	if _, _, _, _, err := edit.EncodePages(&badAlloc, nil); !errors.Is(err, disk.ErrInvalidCommit) {
		t.Fatalf("EncodePages invalid offset = %v, want %v", err, disk.ErrInvalidCommit)
	}

	edit.Reset(nil, 0)
	var badBranchOff = edit.stage(0, editedNode{
		kind:  nodeBranch,
		cells: []cell{{child: disk.PageSize}},
		size:  nodeHeaderSize + slotSize + keyLengthSize + childSize,
	})
	edit.root = badBranchOff
	var goodAlloc = disk.MakePageAllocator(nil, disk.DataStart)
	if _, _, _, _, err := edit.EncodePages(&goodAlloc, nil); !errors.Is(err, errInvalidNode) {
		t.Fatalf("EncodePages invalid branch child = %v, want %v", err, errInvalidNode)
	}
}

func Test_Editor_DeadValueBytes(t *testing.T) {
	var (
		pages = make(map[uint64]*disk.Page)
		next  = uint64(disk.DataStart)
		root  uint64
		read  Reader = func(off uint64) (*disk.Page, error) {
			var p, ok = pages[off]
			if !ok {
				return nil, errors.New("missing page")
			}

			return p, nil
		}
		commit = func(e *Editor) {
			t.Helper()
			var alloc = disk.MakePageAllocator(nil, next)
			var newRoot, offsets, packed, _, err = e.EncodePages(&alloc, func(k, v []byte) (valuelog.Ref, error) {
				return valuelog.Ref{Offset: 100, Length: uint32(len(v))}, nil
			})
			if err != nil {
				t.Fatal(err)
			}

			for i, off := range offsets {
				var p = new(disk.Page)
				copy(p[:], packed[i*disk.PageSize:(i+1)*disk.PageSize])
				pages[off] = p
				if off+disk.PageSize > next {
					next = off + disk.PageSize
				}
			}

			root = newRoot
		}
	)

	var (
		keyInline = []byte("a-inline")
		keyMid    = []byte("b-ext-mid")
		keyLast   = []byte("c-ext-last")
		extLen    = uint32(valuelog.InlineLimit + 64)
	)

	// Initial inserts produce 0 dead value bytes.
	var edit = MakeEditor(read, root)
	if err := edit.Apply(Mutation{Key: keyInline, Value: []byte("small")}); err != nil {
		t.Fatal(err)
	}
	if err := edit.Apply(Mutation{Key: keyMid, Ref: valuelog.Ref{Offset: 1, Length: extLen}, HasRef: true}); err != nil {
		t.Fatal(err)
	}
	if err := edit.Apply(Mutation{Key: keyLast, Ref: valuelog.Ref{Offset: 2, Length: extLen}, HasRef: true}); err != nil {
		t.Fatal(err)
	}
	if got := edit.DeadValueBytes(); got != 0 {
		t.Fatalf("initial DeadValueBytes() = %d, want 0", got)
	}

	commit(&edit)

	// Overwrite inline (0 dead), overwrite middle external, overwrite last external.
	edit.Reset(read, root)
	if err := edit.Apply(Mutation{Key: keyInline, Value: []byte("small2")}); err != nil {
		t.Fatal(err)
	}
	if got := edit.DeadValueBytes(); got != 0 {
		t.Fatalf("after inline overwrite DeadValueBytes() = %d, want 0", got)
	}

	if err := edit.Apply(Mutation{Key: keyMid, Value: []byte("now-inline")}); err != nil {
		t.Fatal(err)
	}
	var wantMid = uint64(valuelog.HeaderSize + len(keyMid) + int(extLen))
	if got := edit.DeadValueBytes(); got != wantMid {
		t.Fatalf("after mid overwrite DeadValueBytes() = %d, want %d", got, wantMid)
	}

	if err := edit.Apply(Mutation{Key: keyLast, Ref: valuelog.Ref{Offset: 3, Length: extLen + 32}, HasRef: true}); err != nil {
		t.Fatal(err)
	}
	var wantBoth = wantMid + uint64(valuelog.HeaderSize+len(keyLast)+int(extLen))
	if got := edit.DeadValueBytes(); got != wantBoth {
		t.Fatalf("after last overwrite DeadValueBytes() = %d, want %d", got, wantBoth)
	}

	commit(&edit)

	// Delete absent key (0 dead), delete inline key (0 dead), delete external key (adds dead bytes).
	edit.Reset(read, root)
	if got := edit.DeadValueBytes(); got != 0 {
		t.Fatalf("after Reset DeadValueBytes() = %d, want 0", got)
	}
	if err := edit.Apply(Mutation{Key: []byte("absent"), Remove: true}); err != nil {
		t.Fatal(err)
	}
	if err := edit.Apply(Mutation{Key: keyInline, Remove: true}); err != nil {
		t.Fatal(err)
	}
	if got := edit.DeadValueBytes(); got != 0 {
		t.Fatalf("after absent+inline delete DeadValueBytes() = %d, want 0", got)
	}

	if err := edit.Apply(Mutation{Key: keyLast, Remove: true}); err != nil {
		t.Fatal(err)
	}
	var wantDel = uint64(valuelog.HeaderSize + len(keyLast) + int(extLen+32))
	if got := edit.DeadValueBytes(); got != wantDel {
		t.Fatalf("after external delete DeadValueBytes() = %d, want %d", got, wantDel)
	}
}
