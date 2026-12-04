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
