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

func Test_Cursor_Next(t *testing.T) {
	var read, root, cells = makeCursorFixture(t)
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
			c, err := MakeCursor(func(offset uint64) (*disk.Page, error) {
				loads = append(loads, offset)
				return read(offset)
			}, root, tt.start)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range cells[tt.from:] {
				got, found, nextErr := c.Next()
				if nextErr != nil || !found || !bytes.Equal(got.Key, want.key) || !bytes.Equal(got.Value, want.value) || got.Ref != want.ref {
					t.Fatalf("next entry for %x = %+v, %t, %v", want.key, got, found, nextErr)
				}
			}

			for range 2 {
				if _, found, nextErr := c.Next(); nextErr != nil || found {
					t.Fatalf("exhausted cursor returned found=%t, error=%v", found, nextErr)
				}
			}

			if !slices.Equal(loads, tt.loads) {
				t.Fatalf("loaded pages %v, want %v", loads, tt.loads)
			}
		})
	}
}

func Test_Cursor_NextInvalidSubtree(t *testing.T) {
	var read, root, cells = makeCursorFixture(t)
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
			c, err := MakeCursor(func(at uint64) (*disk.Page, error) {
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
			if entry, found, nextErr := c.Next(); nextErr != nil || !found || !bytes.Equal(entry.Key, cells[31].key) {
				t.Fatalf("last good entry = %+v, %t, %v", entry, found, nextErr)
			}
			if _, found, nextErr := c.Next(); found || !errors.Is(nextErr, errInvalidNode) {
				t.Fatalf("corrupt subtree yielded found=%t, error=%v", found, nextErr)
			}
		})
	}
}

func Test_Cursor_RejectsMultiNodeCycle(t *testing.T) {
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

	if _, err := MakeCursor(read, pageA, nil); !errors.Is(err, errInvalidNode) {
		t.Fatalf("MakeCursor on multi-node cycle = %v, want %v", err, errInvalidNode)
	}
}

func Test_Cursor_Seek(t *testing.T) {
	var read, root, cells = makeCursorFixture(t)
	var c, err = MakeCursor(read, root, nil)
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
		if err = c.Seek(root, q.key); err != nil {
			t.Fatalf("Seek(%x) failed: %v", q.key, err)
		}

		var entry, found, nextErr = c.Next()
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

	if err = c.Seek(root, cells[34].key); err != nil {
		t.Fatal(err)
	}

	var allocs = testing.AllocsPerRun(100, func() {
		if seekErr := c.Seek(root, cells[10].key); seekErr != nil {
			t.Fatal(seekErr)
		}
		if _, found, nextErr := c.Next(); nextErr != nil || !found {
			t.Fatalf("Next after Seek: found=%t err=%v", found, nextErr)
		}
		if seekErr := c.Seek(root, cells[40].key); seekErr != nil {
			t.Fatal(seekErr)
		}
		if _, found, nextErr := c.Next(); nextErr != nil || !found {
			t.Fatalf("Next after Seek: found=%t err=%v", found, nextErr)
		}
	})
	if allocs != 0 {
		t.Fatalf("Cursor.Seek allocated %.2f allocs/op, want 0", allocs)
	}
}

// BenchmarkCursor_Next times a warm leaf entry and the first entry after each
// type of page boundary. Cursor setup and positioning run outside the timer.
func BenchmarkCursor_Next(b *testing.B) {
	var read, root, cells = makeCursorFixture(b)
	for _, test := range []struct {
		name string
		at   int
	}{
		{"Entry", 1},
		{"LeafBoundary", 15},
		{"SubtreeBoundary", 31},
	} {
		b.Run(test.name, func(b *testing.B) {
			anchor, err := MakeCursor(read, root, cells[test.at].key)
			if err != nil {
				b.Fatal(err)
			}
			if _, found, nextErr := anchor.Next(); nextErr != nil || !found {
				b.Fatalf("position cursor: found=%t, error=%v", found, nextErr)
			}

			var cursors [256]Cursor
			for i := range cursors {
				cursors[i].stack = make([]cursorFrame, len(anchor.stack))
			}

			b.ResetTimer()
			for start := 0; start < b.N; start += len(cursors) {
				b.StopTimer()
				var batch = cursors[:min(b.N-start, len(cursors))]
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
						b.Fatalf("advance cursor: found=%t, error=%v", found, nextErr)
					}
				}
			}
		})
	}
}

func Test_Cursor_corruptDescentAndNext(t *testing.T) {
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

		if _, err := MakeCursor(read, disk.DataStart, []byte("b")); !errors.Is(err, errInvalidNode) {
			t.Fatalf("MakeCursor(corrupt leaf slot) = %v, want %v", err, errInvalidNode)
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

		if _, err := MakeCursor(read, disk.DataStart, []byte("b")); !errors.Is(err, errInvalidNode) {
			t.Fatalf("MakeCursor(corrupt branch slot) = %v, want %v", err, errInvalidNode)
		}
	})

	t.Run("branch self cycle during descend", func(t *testing.T) {
		var p disk.Page
		packTestNode(t, &p, nodeBranch, []cell{{child: disk.DataStart}})
		var read Reader = func(uint64) (*disk.Page, error) {
			return &p, nil
		}

		if _, err := MakeCursor(read, disk.DataStart, nil); !errors.Is(err, errInvalidNode) {
			t.Fatalf("MakeCursor(self cycle) = %v, want %v", err, errInvalidNode)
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

		var c, err = MakeCursor(read, branchOff, nil)
		if err != nil {
			t.Fatalf("MakeCursor() error = %v", err)
		}

		if entry, found, nextErr := c.Next(); nextErr != nil || !found || !bytes.Equal(entry.Key, []byte("a")) {
			t.Fatalf("first Next() = (%+v, %t, %v)", entry, found, nextErr)
		}

		if _, found, nextErr := c.Next(); found || !errors.Is(nextErr, errInvalidNode) {
			t.Fatalf("Next() into corrupt child = (%t, %v), want (false, %v)", found, nextErr, errInvalidNode)
		}
	})
}
