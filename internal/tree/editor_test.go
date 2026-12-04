package tree

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/rand"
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
		var c, err = MakeCursor(read, root, nil)
		if err != nil {
			t.Fatal(err)
		}

		for {
			var entry, found, nextErr = c.Next()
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
