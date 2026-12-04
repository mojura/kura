package tree

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/valuelog"
)

func Test_Node_cell(t *testing.T) {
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
				{},
				{key: []byte("ABCD"), value: bytes.Repeat([]byte{9}, valuelog.InlineLimit)},
				{key: []byte("ABCDE"), ref: valuelog.Ref{Length: valuelog.InlineLimit + 1}},
				{key: []byte("last"), ref: valuelog.Ref{Offset: 1 << 40, Length: 512}},
			},
		},
		{
			name: "branch",
			kind: nodeBranch,
			cells: []cell{
				{key: []byte("ABCD"), child: disk.DataStart},
				{key: []byte("ABCDE"), child: 1 << 40},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(subtest *testing.T) {
			var p disk.Page
			n := packTestNode(subtest, &p, tt.kind, tt.cells)
			if n.kind != tt.kind || n.count != len(tt.cells) {
				subtest.Fatalf("node kind and count = %d, %d, want %d, %d", n.kind, n.count, tt.kind, len(tt.cells))
			}

			for i, want := range tt.cells {
				got, err := n.cell(i)
				if err != nil {
					subtest.Fatal(err)
				}

				if !bytes.Equal(got.key, want.key) || !bytes.Equal(got.value, want.value) || got.child != want.child || got.ref != want.ref {
					subtest.Errorf("cell %d = %+v, want %+v", i, got, want)
				}
			}
		})
	}
}

func Test_Node_search(t *testing.T) {
	var p disk.Page
	n := packTestNode(t, &p, nodeLeaf, []cell{
		{},
		{key: []byte("\x00")},
		{key: []byte("\x00\x00")},
		{key: []byte("AB")},
		{key: []byte("AB\x00")},
		{key: []byte("ABCD")},
		{key: []byte("ABCD\x00")},
		{key: []byte("ABCDF")},
		{key: []byte("ABCE")},
	})

	var tests = []struct {
		key   string
		index int
		found bool
	}{
		{"", 0, true},
		{"\x00", 1, true},
		{"\x00\x00", 2, true},
		{"\x00\x00\x00", 3, false},
		{"AB", 3, true},
		{"AB\x00", 4, true},
		{"AB\x00\x00", 5, false},
		{"ABCD", 5, true},
		{"ABCD\x00", 6, true},
		{"ABCDE", 7, false},
		{"ABCDF", 7, true},
		{"ABCDG", 8, false},
		{"ABCE", 8, true},
		{"Z", 9, false},
	}

	for _, tt := range tests {
		i, found, err := n.search([]byte(tt.key))
		if err != nil || i != tt.index || found != tt.found {
			t.Errorf("search(%q) = (%d, %t, %v), want (%d, %t, nil)", tt.key, i, found, err, tt.index, tt.found)
		}
	}

	var slot = nodeHeaderSize + 5*slotSize
	if got := p[slot : slot+hintSize]; !bytes.Equal(got, []byte("ABCD")) {
		t.Errorf("stored prefix = %x, want 41424344", got)
	}
}

func Test_Node_searchSkipsUnrelatedCells(t *testing.T) {
	var p disk.Page
	n := packTestNode(t, &p, nodeLeaf, []cell{
		{key: []byte("a")},
		{key: []byte("b")},
		{key: []byte("c")},
		{key: []byte("d")},
		{key: []byte("e")},
	})
	var midpointOffset = nodeHeaderSize + 2*slotSize + hintSize
	binary.LittleEndian.PutUint16(p[midpointOffset:], 0)
	if i, found, err := n.search([]byte("a")); i != 0 || !found || err != nil {
		t.Errorf("search with a different hint = (%d, %t, %v), want (0, true, nil)", i, found, err)
	}

	if _, _, err := n.search([]byte("c")); !errors.Is(err, errInvalidNode) {
		t.Errorf("search with a matching hint error = %v, want %v", err, errInvalidNode)
	}
}

func Test_Node_childIndex(t *testing.T) {
	var p disk.Page
	n := packTestNode(t, &p, nodeBranch, []cell{
		{key: []byte("blue"), child: disk.DataStart},
		{key: []byte("cyan"), child: disk.DataStart + disk.PageSize},
		{key: []byte("green"), child: disk.DataStart + 2*disk.PageSize},
	})
	var tests = []struct {
		key   string
		index int
	}{
		{"amber", 0},
		{"blue", 0},
		{"blue-green", 0},
		{"cyan", 1},
		{"gold", 1},
		{"green", 2},
		{"red", 2},
	}

	for _, tt := range tests {
		i, err := n.childIndex([]byte(tt.key))
		if err != nil || i != tt.index {
			t.Errorf("childIndex(%q) = (%d, %v), want (%d, nil)", tt.key, i, err, tt.index)
		}
	}
}

func Test_makeNode_invalidHeader(t *testing.T) {
	var tests = []struct {
		name   string
		change func(*disk.Page)
	}{
		{"unknown kind", func(p *disk.Page) { p[0] = 0 }},
		{"free space outside page", func(p *disk.Page) { binary.LittleEndian.PutUint16(p[3:], disk.PageSize+1) }},
		{"directory overlaps cells", func(p *disk.Page) { binary.LittleEndian.PutUint16(p[1:], disk.PageSize) }},
		{"empty count with occupied cells", func(p *disk.Page) { binary.LittleEndian.PutUint16(p[1:], 0) }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(subtest *testing.T) {
			var p disk.Page
			packTestNode(subtest, &p, nodeLeaf, []cell{{key: []byte("x")}})
			tt.change(&p)
			if _, err := makeNode(&p); !errors.Is(err, errInvalidNode) {
				subtest.Errorf("makeNode error = %v, want %v", err, errInvalidNode)
			}
		})
	}
}

func Test_Node_cellInvalidData(t *testing.T) {
	var tests = []struct {
		name   string
		change func(*disk.Page, int)
	}{
		{
			"offset inside directory",
			func(p *disk.Page, _ int) { binary.LittleEndian.PutUint16(p[nodeHeaderSize+hintSize:], nodeHeaderSize) },
		},
		{"key extends beyond cell", func(p *disk.Page, start int) { binary.LittleEndian.PutUint16(p[start:], 16) }},
		{"inline length exceeds body", func(p *disk.Page, start int) { p[start+keyLengthSize+1] = 2 }},
		{"external body too short", func(p *disk.Page, start int) { p[start+keyLengthSize+1] = externalFlag }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(subtest *testing.T) {
			var p disk.Page
			n := packTestNode(subtest, &p, nodeLeaf, []cell{{key: []byte("x"), value: []byte("v")}})
			tt.change(&p, n.cellOffset(0))
			if _, err := n.cell(0); !errors.Is(err, errInvalidNode) {
				subtest.Errorf("cell(0) error = %v, want %v", err, errInvalidNode)
			}
		})
	}
}

func Test_Node_Child(t *testing.T) {
	var p disk.Page
	const child = disk.DataStart
	const parent = child + disk.PageSize
	n := packTestNode(t, &p, nodeBranch, []cell{{child: child}})

	if offset, err := n.Child(0, parent); offset != child || err != nil {
		t.Fatalf("Child returned %d, %v, want %d", offset, err, child)
	}
	if _, err := n.Child(1, parent); !errors.Is(err, errInvalidNode) {
		t.Fatalf("Child outside slots returned %v", err)
	}
	_, body, err := n.parts(0)
	if err != nil {
		t.Fatal(err)
	}
	for _, offset := range []uint64{0, disk.PageSize, child + 1, parent} {
		binary.LittleEndian.PutUint64(body, offset)
		if got, childErr := n.Child(0, parent); got != 0 || !errors.Is(childErr, errInvalidNode) {
			t.Errorf("Child for invalid offset %d returned %d, %v", offset, got, childErr)
		}
	}

	const higher = parent + disk.PageSize
	binary.LittleEndian.PutUint64(body, higher)
	if got, childErr := n.Child(0, parent); got != higher || childErr != nil {
		t.Fatalf("Child for recycled higher offset %d returned %d, %v", higher, got, childErr)
	}

	n = packTestNode(t, &p, nodeLeaf, []cell{{}})
	if _, err = n.Child(0, parent); !errors.Is(err, errInvalidNode) {
		t.Fatalf("Child on a leaf returned %v", err)
	}
	p[0] = byte(nodeBranch)
	if n, err = makeNode(&p); err != nil {
		t.Fatal(err)
	}
	if _, err = n.Child(0, parent); !errors.Is(err, errInvalidNode) {
		t.Fatalf("Child with a short reference returned %v", err)
	}
}

func Test_Node_childFor(t *testing.T) {
	var p disk.Page
	const (
		c0     = disk.DataStart
		c1     = disk.DataStart + disk.PageSize
		c2     = disk.DataStart + 2*disk.PageSize
		parent = disk.DataStart + 3*disk.PageSize
	)

	n := packTestNode(t, &p, nodeBranch, []cell{
		{key: []byte("blue"), child: c0},
		{key: []byte("cyan"), child: c1},
		{key: []byte("green"), child: c2},
	})

	var tests = []struct {
		key  string
		want uint64
	}{
		{"amber", c0},
		{"blue", c0},
		{"blue-green", c0},
		{"cyan", c1},
		{"gold", c1},
		{"green", c2},
		{"red", c2},
	}

	for _, tt := range tests {
		got, err := n.childFor([]byte(tt.key), parent)
		if err != nil || got != tt.want {
			t.Errorf("childFor(%q) = (%d, %v), want (%d, nil)", tt.key, got, err, tt.want)
		}
	}

	if _, err := n.childFor([]byte("cyan"), c1); !errors.Is(err, errInvalidNode) {
		t.Errorf("childFor cyclic exact match = %v, want %v", err, errInvalidNode)
	}
	if _, err := n.childFor([]byte("gold"), c1); !errors.Is(err, errInvalidNode) {
		t.Errorf("childFor cyclic lower bound = %v, want %v", err, errInvalidNode)
	}
}

func Test_Node_entryWithEnd(t *testing.T) {
	var p disk.Page
	n := packTestNode(t, &p, nodeLeaf, []cell{
		{key: []byte("alpha"), value: []byte("one")},
		{key: []byte("beta"), value: []byte("two")},
	})

	var (
		e0    Entry
		start int
		err   error
	)

	if e0, start, err = n.entryWithEnd(0, disk.PageSize); err != nil {
		t.Fatalf("entryWithEnd(0) error = %v", err)
	}
	if !bytes.Equal(e0.Key, []byte("alpha")) || !bytes.Equal(e0.Value, []byte("one")) {
		t.Fatalf("entryWithEnd(0) = %+v", e0)
	}

	var e1 Entry
	if e1, _, err = n.entryWithEnd(1, start); err != nil {
		t.Fatalf("entryWithEnd(1) error = %v", err)
	}
	if !bytes.Equal(e1.Key, []byte("beta")) || !bytes.Equal(e1.Value, []byte("two")) {
		t.Fatalf("entryWithEnd(1) = %+v", e1)
	}

	if _, _, err = n.entryWithEnd(0, disk.PageSize+1); !errors.Is(err, errInvalidNode) {
		t.Errorf("entryWithEnd out-of-page end = %v, want %v", err, errInvalidNode)
	}
	if _, _, err = n.entryWithEnd(2, start); !errors.Is(err, errInvalidNode) {
		t.Errorf("entryWithEnd out-of-range slot = %v, want %v", err, errInvalidNode)
	}
}

func Test_Reader_GetRejectsMultiNodeCycle(t *testing.T) {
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

	if _, _, err := read.Get(pageA, []byte("k")); !errors.Is(err, errInvalidNode) {
		t.Fatalf("Reader.Get on multi-node cycle = %v, want %v", err, errInvalidNode)
	}
}
