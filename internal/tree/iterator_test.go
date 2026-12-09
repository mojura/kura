package tree

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/valuelog"
)

func Test_Iterator_Next(t *testing.T) {
	var read, root, cells = makeIteratorFixture(t)
	const (
		first = disk.DataStart
		page  = disk.PageSize
	)
	var tests = []struct {
		name  string
		start []byte
		from  int
		loads []uint64
	}{
		{"unbounded", nil, 0, []uint64{root, first + 4*page, first, first + page, first + 5*page, first + 2*page, first + 3*page}},
		{"explicit empty", []byte{}, 0, []uint64{root, first + 4*page, first, first + page, first + 5*page, first + 2*page, first + 3*page}},
		{"gap after leaf", []byte{0x3d}, 16, []uint64{root, first + 4*page, first, first + page, first + 5*page, first + 2*page, first + 3*page}},
		{"gap after subtree", []byte{0x7d}, 32, []uint64{root, first + 4*page, first + page, first + 5*page, first + 2*page, first + 3*page}},
		{"exact seek", cells[34].key, 34, []uint64{root, first + 5*page, first + 2*page, first + 3*page}},
		{"past end", []byte{0xff}, len(cells), []uint64{root, first + 5*page, first + 3*page}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var loads []uint64
			it, err := MakeIterator(func(offset uint64) (*disk.Page, error) {
				loads = append(loads, offset)
				return read(offset)
			}, root, tt.start)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range cells[tt.from:] {
				got, found, nextErr := it.Next()
				if nextErr != nil || !found || !bytes.Equal(got.Key, want.key) || !bytes.Equal(got.Value, want.value) || got.Ref != want.ref {
					t.Fatalf("next entry for %x = %+v, %t, %v", want.key, got, found, nextErr)
				}
			}

			for range 2 {
				if _, found, nextErr := it.Next(); nextErr != nil || found {
					t.Fatalf("exhausted iterator returned found=%t, error=%v", found, nextErr)
				}
			}

			if !slices.Equal(loads, tt.loads) {
				t.Fatalf("loaded pages %v, want %v", loads, tt.loads)
			}
		})
	}
}

func Test_Iterator_NextInvalidSubtree(t *testing.T) {
	var read, root, cells = makeIteratorFixture(t)
	const offset = disk.DataStart + 2*disk.PageSize
	var tests = []struct {
		name    string
		corrupt func(*disk.Page)
	}{
		{"invalid header", func(p *disk.Page) { p[0] = 0 }},
		{"invalid external length", func(p *disk.Page) {
			var start = int(binary.LittleEndian.Uint16(p[nodeHeaderSize+hintSize:]))
			var at = start + keyLengthSize + len(cells[32].key) + valueFlagSize + 8
			binary.LittleEndian.PutUint32(p[at:], valuelog.InlineLimit)
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			it, err := MakeIterator(func(at uint64) (*disk.Page, error) {
				p, readErr := read(at)
				if readErr != nil || at != offset {
					return p, readErr
				}

				var corrupted = *p
				tt.corrupt(&corrupted)
				return &corrupted, nil
			}, root, cells[31].key)
			if err != nil {
				t.Fatal(err)
			}
			if entry, found, nextErr := it.Next(); nextErr != nil || !found || !bytes.Equal(entry.Key, cells[31].key) {
				t.Fatalf("last good entry = %+v, %t, %v", entry, found, nextErr)
			}
			if _, found, nextErr := it.Next(); found || !errors.Is(nextErr, errInvalidNode) {
				t.Fatalf("corrupt subtree yielded found=%t, error=%v", found, nextErr)
			}
		})
	}
}

func Test_Iterator_RejectsMultiNodeCycle(t *testing.T) {
	const (
		pageA = disk.DataStart
		pageB = disk.DataStart + disk.PageSize
	)

	var (
		pA disk.Page
		pB disk.Page
	)

	if err := packNode(&pA, nodeBranch, []cell{{child: pageB}}); err != nil {
		t.Fatal(err)
	}
	if err := packNode(&pB, nodeBranch, []cell{{child: pageA}}); err != nil {
		t.Fatal(err)
	}

	var read Reader = func(offset uint64) (*disk.Page, error) {
		switch offset {
		case pageA:
			return &pA, nil
		case pageB:
			return &pB, nil
		default:
			return nil, errInvalidNode
		}
	}

	if _, err := MakeIterator(read, pageA, nil); !errors.Is(err, errInvalidNode) {
		t.Fatalf("MakeIterator on multi-node cycle = %v, want %v", err, errInvalidNode)
	}
}

func Test_Iterator_Seek(t *testing.T) {
	var read, root, cells = makeIteratorFixture(t)
	var it, err = MakeIterator(read, root, nil)
	if err != nil {
		t.Fatal(err)
	}

	var queries = []struct {
		key  []byte
		want int
	}{
		{key: cells[34].key, want: 34},
		{key: cells[2].key, want: 2},
		{key: []byte{0x7d}, want: 32},
		{key: []byte{}, want: 0},
		{key: []byte{0x00}, want: 1},
		{key: []byte{0xff}, want: len(cells)},
		{key: cells[15].key, want: 15},
	}

	for _, q := range queries {
		if err = it.Seek(root, q.key); err != nil {
			t.Fatalf("Seek(%x) failed: %v", q.key, err)
		}

		var entry, found, nextErr = it.Next()
		if q.want == len(cells) {
			if nextErr != nil || found {
				t.Fatalf("Seek(%x) -> Next() = found:%t err:%v, want exhausted", q.key, found, nextErr)
			}
			continue
		}

		if nextErr != nil || !found || !bytes.Equal(entry.Key, cells[q.want].key) {
			t.Fatalf("Seek(%x) -> Next() = %x, %t, %v, want %x", q.key, entry.Key, found, nextErr, cells[q.want].key)
		}
	}

	if err = it.Seek(root, cells[34].key); err != nil {
		t.Fatal(err)
	}

	var allocs = testing.AllocsPerRun(100, func() {
		if seekErr := it.Seek(root, cells[10].key); seekErr != nil {
			t.Fatal(seekErr)
		}
		if _, found, nextErr := it.Next(); nextErr != nil || !found {
			t.Fatalf("Next after Seek: found=%t err=%v", found, nextErr)
		}
		if seekErr := it.Seek(root, cells[40].key); seekErr != nil {
			t.Fatal(seekErr)
		}
		if _, found, nextErr := it.Next(); nextErr != nil || !found {
			t.Fatalf("Next after Seek: found=%t err=%v", found, nextErr)
		}
	})
	if allocs != 0 {
		t.Fatalf("Iterator.Seek allocated %.2f allocs/op, want 0", allocs)
	}
}

// BenchmarkIterator_Next times a warm leaf entry and the first entry after each
// type of page boundary. Iterator setup and positioning run outside the timer.
func BenchmarkIterator_Next(b *testing.B) {
	var read, root, cells = makeIteratorFixture(b)
	for _, test := range []struct {
		name string
		at   int
	}{
		{"Entry", 1},
		{"LeafBoundary", 15},
		{"SubtreeBoundary", 31},
	} {
		b.Run(test.name, func(b *testing.B) {
			anchor, err := MakeIterator(read, root, cells[test.at].key)
			if err != nil {
				b.Fatal(err)
			}
			if _, found, nextErr := anchor.Next(); nextErr != nil || !found {
				b.Fatalf("position iterator: found=%t, error=%v", found, nextErr)
			}

			var iterators [256]Iterator
			for i := range iterators {
				iterators[i].stack = make([]iteratorFrame, len(anchor.stack))
			}

			b.ResetTimer()
			for start := 0; start < b.N; start += len(iterators) {
				b.StopTimer()
				var batch = iterators[:min(b.N-start, len(iterators))]
				for i := range batch {
					var stack = batch[i].stack[:len(anchor.stack)]
					copy(stack, anchor.stack)
					batch[i] = anchor
					batch[i].stack = stack
				}

				b.StartTimer()
				for i := range batch {
					entry, found, nextErr := batch[i].Next()
					if nextErr != nil || !found || !bytes.Equal(entry.Key, cells[test.at+1].key) {
						b.Fatalf("advance iterator: found=%t, error=%v", found, nextErr)
					}
				}
			}
		})
	}
}

func Test_Iterator_corruptDescentAndNext(t *testing.T) {
	t.Run("leaf search error during Seek", func(t *testing.T) {
		var p disk.Page
		packTestNode(t, &p, nodeLeaf, []cell{
			{key: []byte("a"), value: []byte("1")},
			{key: []byte("b"), value: []byte("2")},
			{key: []byte("c"), value: []byte("3")},
		})

		binary.LittleEndian.PutUint16(p[nodeHeaderSize+slotSize+hintSize:], 0)
		var read Reader = func(uint64) (*disk.Page, error) {
			return &p, nil
		}

		if _, err := MakeIterator(read, disk.DataStart, []byte("b")); !errors.Is(err, errInvalidNode) {
			t.Fatalf("MakeIterator(corrupt leaf slot) = %v, want %v", err, errInvalidNode)
		}
	})

	t.Run("branch childIndex error during Seek", func(t *testing.T) {
		var p disk.Page
		packTestNode(t, &p, nodeBranch, []cell{
			{key: []byte("a"), child: disk.DataStart + disk.PageSize},
			{key: []byte("b"), child: disk.DataStart + 2*disk.PageSize},
			{key: []byte("c"), child: disk.DataStart + 3*disk.PageSize},
		})

		binary.LittleEndian.PutUint16(p[nodeHeaderSize+slotSize+hintSize:], 0)
		var read Reader = func(uint64) (*disk.Page, error) {
			return &p, nil
		}

		if _, err := MakeIterator(read, disk.DataStart, []byte("b")); !errors.Is(err, errInvalidNode) {
			t.Fatalf("MakeIterator(corrupt branch slot) = %v, want %v", err, errInvalidNode)
		}
	})

	t.Run("branch self cycle during descend", func(t *testing.T) {
		var p disk.Page
		packTestNode(t, &p, nodeBranch, []cell{{child: disk.DataStart}})
		var read Reader = func(uint64) (*disk.Page, error) {
			return &p, nil
		}

		if _, err := MakeIterator(read, disk.DataStart, nil); !errors.Is(err, errInvalidNode) {
			t.Fatalf("MakeIterator(self cycle) = %v, want %v", err, errInvalidNode)
		}
	})

	t.Run("nextLeaf corrupt sibling child reference", func(t *testing.T) {
		const (
			leafOff   = disk.DataStart
			branchOff = disk.DataStart + disk.PageSize
		)

		var (
			leafPage   disk.Page
			branchPage disk.Page
		)

		packTestNode(t, &leafPage, nodeLeaf, []cell{{key: []byte("a"), value: []byte("1")}})
		packTestNode(t, &branchPage, nodeBranch, []cell{
			{child: leafOff},
			{key: []byte("b"), child: branchOff}, // self-cycle on second child
		})

		var read Reader = func(offset uint64) (*disk.Page, error) {
			switch offset {
			case leafOff:
				return &leafPage, nil
			case branchOff:
				return &branchPage, nil
			default:
				return nil, errInvalidNode
			}
		}

		var it, err = MakeIterator(read, branchOff, nil)
		if err != nil {
			t.Fatalf("MakeIterator() error = %v", err)
		}

		if entry, found, nextErr := it.Next(); nextErr != nil || !found || !bytes.Equal(entry.Key, []byte("a")) {
			t.Fatalf("first Next() = (%+v, %t, %v)", entry, found, nextErr)
		}

		if _, found, nextErr := it.Next(); found || !errors.Is(nextErr, errInvalidNode) {
			t.Fatalf("Next() into corrupt child = (%t, %v), want (false, %v)", found, nextErr, errInvalidNode)
		}
	})
}

func Test_Iterator_Prev(t *testing.T) {
	var read, root, cells = makeIteratorFixture(t)
	const (
		first = disk.DataStart
		page  = disk.PageSize
	)

	var tests = []struct {
		name  string
		setup func(*Iterator) error
		from  int
		loads []uint64
	}{
		{
			name:  "SeekLast full backward",
			setup: func(it *Iterator) error { return it.SeekLast(root) },
			from:  len(cells) - 1,
			loads: []uint64{root, first + 5*page, first + 3*page, first + 2*page, first + 4*page, first + page, first},
		},
		{
			name:  "past end",
			setup: func(it *Iterator) error { return it.Seek(root, []byte{0xff}) },
			from:  len(cells) - 1,
			loads: []uint64{root, first + 5*page, first + 3*page, first + 2*page, first + 4*page, first + page, first},
		},
		{
			name:  "subtree boundary",
			setup: func(it *Iterator) error { return it.Seek(root, cells[32].key) },
			from:  31,
			loads: []uint64{root, first + 5*page, first + 2*page, first + 4*page, first + page, first},
		},
		{
			name:  "leaf boundary",
			setup: func(it *Iterator) error { return it.Seek(root, cells[16].key) },
			from:  15,
			loads: []uint64{root, first + 4*page, first + page, first},
		},
		{
			name:  "gap between subtrees",
			setup: func(it *Iterator) error { return it.Seek(root, []byte{0x7d}) },
			from:  31,
			loads: []uint64{root, first + 4*page, first + page, first},
		},
		{
			name:  "before first",
			setup: func(it *Iterator) error { return it.Seek(root, nil) },
			from:  -1,
			loads: []uint64{root, first + 4*page, first},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var loads []uint64
			var it = Iterator{
				read: func(offset uint64) (*disk.Page, error) {
					loads = append(loads, offset)
					return read(offset)
				},
			}

			if err := tt.setup(&it); err != nil {
				t.Fatal(err)
			}

			for i := tt.from; i >= 0; i-- {
				var want = cells[i]
				var got, found, err = it.Prev()
				if err != nil || !found || !bytes.Equal(got.Key, want.key) || !bytes.Equal(got.Value, want.value) || got.Ref != want.ref {
					t.Fatalf("prev entry %d (%x) = %+v, %t, %v", i, want.key, got, found, err)
				}
			}

			for range 2 {
				if _, found, err := it.Prev(); err != nil || found {
					t.Fatalf("exhausted iterator Prev() returned found=%t, error=%v", found, err)
				}
			}

			if !slices.Equal(loads, tt.loads) {
				t.Fatalf("loaded pages %v, want %v", loads, tt.loads)
			}
		})
	}
}

func Test_Iterator_SeekLastAndPrevEdgeTrees(t *testing.T) {
	t.Run("empty tree root zero", func(t *testing.T) {
		var it = Iterator{
			read: func(uint64) (*disk.Page, error) {
				t.Fatal("unexpected read on empty tree")
				return nil, nil
			},
		}

		if err := it.SeekLast(0); err != nil {
			t.Fatal(err)
		}
		if _, found, err := it.Prev(); err != nil || found {
			t.Fatalf("Prev on empty tree = (%t, %v), want (false, nil)", found, err)
		}
		if _, found, err := it.Next(); err != nil || found {
			t.Fatalf("Next on empty tree = (%t, %v), want (false, nil)", found, err)
		}
	})

	t.Run("empty leaf root", func(t *testing.T) {
		var p disk.Page
		packTestNode(t, &p, nodeLeaf, nil)
		var it = Iterator{
			read: func(uint64) (*disk.Page, error) {
				return &p, nil
			},
		}

		if err := it.SeekLast(disk.DataStart); err != nil {
			t.Fatal(err)
		}
		if _, found, err := it.Prev(); err != nil || found {
			t.Fatalf("Prev on empty leaf = (%t, %v), want (false, nil)", found, err)
		}
	})

	t.Run("single entry leaf", func(t *testing.T) {
		var p disk.Page
		packTestNode(t, &p, nodeLeaf, []cell{{key: []byte("only"), value: []byte("val")}})
		var it, err = MakeIterator(func(uint64) (*disk.Page, error) {
			return &p, nil
		}, disk.DataStart, nil)
		if err != nil {
			t.Fatal(err)
		}

		if err = it.SeekLast(disk.DataStart); err != nil {
			t.Fatal(err)
		}

		var got, found, prevErr = it.Prev()
		if prevErr != nil || !found || string(got.Key) != "only" || string(got.Value) != "val" {
			t.Fatalf("Prev = (%+v, %t, %v)", got, found, prevErr)
		}
		if _, found, prevErr = it.Prev(); prevErr != nil || found {
			t.Fatalf("second Prev = (%t, %v), want (false, nil)", found, prevErr)
		}
		if got, found, prevErr = it.Next(); prevErr != nil || !found || string(got.Key) != "only" {
			t.Fatalf("Next after Prev exhaustion = (%+v, %t, %v)", got, found, prevErr)
		}
	})
}

func Test_Iterator_DirectionSwitch(t *testing.T) {
	var read, root, cells = makeIteratorFixture(t)
	var it, err = MakeIterator(read, root, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Walk forward past leaf and subtree boundaries, then reverse across them.
	if err = it.Seek(root, cells[14].key); err != nil {
		t.Fatal(err)
	}

	var wantIdx = []int{14, 15, 16, 17}
	for _, idx := range wantIdx {
		var got, found, nextErr = it.Next()
		if nextErr != nil || !found || !bytes.Equal(got.Key, cells[idx].key) {
			t.Fatalf("Next(%d) = (%x, %t, %v)", idx, got.Key, found, nextErr)
		}
	}

	for _, idx := range []int{17, 16, 15, 14} {
		var got, found, prevErr = it.Prev()
		if prevErr != nil || !found || !bytes.Equal(got.Key, cells[idx].key) {
			t.Fatalf("Prev(%d) = (%x, %t, %v)", idx, got.Key, found, prevErr)
		}
	}

	for _, idx := range []int{14, 15, 16} {
		var got, found, nextErr = it.Next()
		if nextErr != nil || !found || !bytes.Equal(got.Key, cells[idx].key) {
			t.Fatalf("Next again(%d) = (%x, %t, %v)", idx, got.Key, found, nextErr)
		}
	}

	// Exhausting Next() preserves stack so Prev() still traverses all leaves backward.
	if err = it.Seek(root, cells[62].key); err != nil {
		t.Fatal(err)
	}
	for _, idx := range []int{62, 63} {
		var got, found, nextErr = it.Next()
		if nextErr != nil || !found || !bytes.Equal(got.Key, cells[idx].key) {
			t.Fatalf("tail Next(%d) = (%x, %t, %v)", idx, got.Key, found, nextErr)
		}
	}

	if _, found, nextErr := it.Next(); nextErr != nil || found {
		t.Fatalf("tail Next exhaustion = (%t, %v), want (false, nil)", found, nextErr)
	}

	for i := len(cells) - 1; i >= 0; i-- {
		var got, found, prevErr = it.Prev()
		if prevErr != nil || !found || !bytes.Equal(got.Key, cells[i].key) {
			t.Fatalf("Prev after Next exhaustion at %d = (%x, %t, %v)", i, got.Key, found, prevErr)
		}
	}

	if _, found, prevErr := it.Prev(); prevErr != nil || found {
		t.Fatalf("start Prev exhaustion = (%t, %v), want (false, nil)", found, prevErr)
	}

	// Exhausting Prev() preserves stack so Next() still traverses all leaves forward.
	for i := range cells {
		var got, found, nextErr = it.Next()
		if nextErr != nil || !found || !bytes.Equal(got.Key, cells[i].key) {
			t.Fatalf("Next after Prev exhaustion at %d = (%x, %t, %v)", i, got.Key, found, nextErr)
		}
	}

	// Zero-allocation check for SeekLast + Prev + Next once stack capacity is warmed.
	var allocs = testing.AllocsPerRun(100, func() {
		if seekErr := it.SeekLast(root); seekErr != nil {
			t.Fatal(seekErr)
		}
		if _, found, prevErr := it.Prev(); prevErr != nil || !found {
			t.Fatalf("Prev after SeekLast: found=%t err=%v", found, prevErr)
		}
		if _, found, nextErr := it.Next(); nextErr != nil || !found {
			t.Fatalf("Next after Prev: found=%t err=%v", found, nextErr)
		}
	})
	if allocs != 0 {
		t.Fatalf("Iterator.SeekLast/Prev/Next allocated %.2f allocs/op, want 0", allocs)
	}
}

func Test_Iterator_PrevCorrupt(t *testing.T) {
	t.Run("prevLeaf corrupt sibling child reference", func(t *testing.T) {
		const (
			leafOff   = disk.DataStart
			branchOff = disk.DataStart + disk.PageSize
		)

		var (
			leafPage   disk.Page
			branchPage disk.Page
		)

		packTestNode(t, &leafPage, nodeLeaf, []cell{{key: []byte("b"), value: []byte("2")}})
		packTestNode(t, &branchPage, nodeBranch, []cell{
			{child: branchOff}, // self-cycle on first child
			{key: []byte("b"), child: leafOff},
		})

		var read Reader = func(offset uint64) (*disk.Page, error) {
			switch offset {
			case leafOff:
				return &leafPage, nil
			case branchOff:
				return &branchPage, nil
			default:
				return nil, errInvalidNode
			}
		}

		var it = Iterator{read: read}
		if err := it.SeekLast(branchOff); err != nil {
			t.Fatalf("SeekLast() error = %v", err)
		}
		if entry, found, prevErr := it.Prev(); prevErr != nil || !found || !bytes.Equal(entry.Key, []byte("b")) {
			t.Fatalf("first Prev() = (%+v, %t, %v)", entry, found, prevErr)
		}
		if _, found, prevErr := it.Prev(); found || !errors.Is(prevErr, errInvalidNode) {
			t.Fatalf("Prev() into corrupt child = (%t, %v), want (false, %v)", found, prevErr, errInvalidNode)
		}
	})

	t.Run("corrupt leaf cell on Prev", func(t *testing.T) {
		var p disk.Page
		packTestNode(t, &p, nodeLeaf, []cell{
			{key: []byte("a"), value: []byte("1")},
			{key: []byte("b"), value: []byte("2")},
		})

		binary.LittleEndian.PutUint16(p[nodeHeaderSize+hintSize:], 0)
		var it = Iterator{
			read: func(uint64) (*disk.Page, error) {
				return &p, nil
			},
		}

		if err := it.SeekLast(disk.DataStart); err != nil {
			t.Fatal(err)
		}
		if _, found, prevErr := it.Prev(); found || !errors.Is(prevErr, errInvalidNode) {
			t.Fatalf("Prev() on corrupt cell = (%t, %v), want (false, %v)", found, prevErr, errInvalidNode)
		}
	})
}

func Test_Iterator_SeekLastErrors(t *testing.T) {
	t.Run("multi-node cycle hits maxTreeDepth", func(t *testing.T) {
		const (
			pageA = disk.DataStart
			pageB = disk.DataStart + disk.PageSize
		)

		var (
			pA disk.Page
			pB disk.Page
		)

		packTestNode(t, &pA, nodeBranch, []cell{{child: pageB}})
		packTestNode(t, &pB, nodeBranch, []cell{{child: pageA}})

		var it = Iterator{
			read: func(offset uint64) (*disk.Page, error) {
				switch offset {
				case pageA:
					return &pA, nil
				case pageB:
					return &pB, nil
				default:
					return nil, errInvalidNode
				}
			},
		}

		if err := it.SeekLast(pageA); !errors.Is(err, errInvalidNode) {
			t.Fatalf("SeekLast on multi-node cycle = %v, want %v", err, errInvalidNode)
		}
	})

	t.Run("reader error during descendLast", func(t *testing.T) {
		var wantErr = errors.New("injected read error")
		var it = Iterator{
			read: func(uint64) (*disk.Page, error) {
				return nil, wantErr
			},
		}

		if err := it.SeekLast(disk.DataStart); !errors.Is(err, wantErr) {
			t.Fatalf("SeekLast on reader error = %v, want %v", err, wantErr)
		}
	})

	t.Run("self cycle on last child during descendLast", func(t *testing.T) {
		var p disk.Page
		packTestNode(t, &p, nodeBranch, []cell{
			{child: disk.DataStart + disk.PageSize},
			{key: []byte("b"), child: disk.DataStart},
		})

		var it = Iterator{
			read: func(uint64) (*disk.Page, error) {
				return &p, nil
			},
		}

		if err := it.SeekLast(disk.DataStart); !errors.Is(err, errInvalidNode) {
			t.Fatalf("SeekLast on self-cycle last child = %v, want %v", err, errInvalidNode)
		}
	})
}

func Test_Iterator_EdgeTreesAndSeek(t *testing.T) {
	t.Run("empty tree root zero", func(t *testing.T) {
		var read Reader = func(uint64) (*disk.Page, error) {
			t.Fatal("unexpected read on empty tree")
			return nil, nil
		}

		for _, start := range [][]byte{nil, {}, []byte("a")} {
			var it, err = MakeIterator(read, 0, start)
			if err != nil {
				t.Fatalf("MakeIterator(0, %x) error = %v", start, err)
			}

			for range 2 {
				if _, found, nextErr := it.Next(); nextErr != nil || found {
					t.Fatalf("Next on empty tree = (%t, %v), want (false, nil)", found, nextErr)
				}
			}

			if err = it.Seek(0, []byte("z")); err != nil {
				t.Fatalf("Seek on empty tree error = %v", err)
			}
			if _, found, nextErr := it.Next(); nextErr != nil || found {
				t.Fatalf("Next after Seek on empty tree = (%t, %v), want (false, nil)", found, nextErr)
			}
		}
	})

	t.Run("single leaf inline and external cells", func(t *testing.T) {
		var cells = []cell{
			{key: []byte("b"), value: []byte("inline-b")},
			{key: []byte("d"), ref: valuelog.Ref{Offset: 1024, Length: valuelog.InlineLimit + 16}},
			{key: []byte("f"), value: []byte("inline-f")},
			{key: []byte("h"), ref: valuelog.Ref{Offset: 2048, Length: valuelog.InlineLimit + 64}},
		}

		var p disk.Page
		packTestNode(t, &p, nodeLeaf, cells)

		var read Reader = func(uint64) (*disk.Page, error) {
			return &p, nil
		}

		var it, err = MakeIterator(read, disk.DataStart, nil)
		if err != nil {
			t.Fatal(err)
		}

		type seekCase struct {
			name    string
			target  []byte
			wantIdx int
		}

		var tests = []seekCase{
			{name: "before first", target: []byte("a"), wantIdx: 0},
			{name: "exact inline", target: []byte("b"), wantIdx: 0},
			{name: "between to external", target: []byte("c"), wantIdx: 1},
			{name: "exact external", target: []byte("d"), wantIdx: 1},
			{name: "forward exact last external", target: []byte("h"), wantIdx: 3},
			{name: "backward exact inline", target: []byte("f"), wantIdx: 2},
			{name: "backward before first", target: nil, wantIdx: 0},
			{name: "past last key", target: []byte("z"), wantIdx: len(cells)},
			{name: "re-seek after EOF", target: []byte("d"), wantIdx: 1},
		}

		for _, tt := range tests {
			if err = it.Seek(disk.DataStart, tt.target); err != nil {
				t.Fatalf("%s: Seek(%x) error = %v", tt.name, tt.target, err)
			}

			var got, found, nextErr = it.Next()
			if tt.wantIdx == len(cells) {
				if nextErr != nil || found {
					t.Fatalf("%s: Next() = (%+v, %t, %v), want EOF", tt.name, got, found, nextErr)
				}

				for range 2 {
					if _, found, nextErr = it.Next(); nextErr != nil || found {
						t.Fatalf("%s: post-EOF Next() = (%t, %v), want (false, nil)", tt.name, found, nextErr)
					}
				}

				continue
			}

			var want = cells[tt.wantIdx]
			if nextErr != nil || !found || !bytes.Equal(got.Key, want.key) {
				t.Fatalf("%s: Next() = (%+v, %t, %v), want key %q", tt.name, got, found, nextErr, want.key)
			}

			var wantExternal = want.ref.Length > 0
			var gotExternal = got.Ref.Length > 0
			if gotExternal != wantExternal || got.Ref != want.ref || !bytes.Equal(got.Value, want.value) {
				t.Fatalf("%s: entry = (external=%t ref=%+v val=%q), want (external=%t ref=%+v val=%q)",
					tt.name, gotExternal, got.Ref, got.Value, wantExternal, want.ref, want.value)
			}
		}
	})
}
