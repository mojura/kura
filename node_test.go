package kura

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

func Test_node_cell(t *testing.T) {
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
				{key: []byte("ABCD"), value: bytes.Repeat([]byte{9}, maxInlineValue)},
				{key: []byte("ABCDE"), ref: valueRef{length: maxInlineValue + 1}},
				{key: []byte("last"), ref: valueRef{offset: 1 << 40, length: 512}},
			},
		},
		{
			name: "branch",
			kind: nodeBranch,
			cells: []cell{
				{key: []byte("ABCD"), child: dataStart},
				{key: []byte("ABCDE"), child: 1 << 40},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var p page
			n := packTestNode(t, &p, tt.kind, tt.cells)
			if n.kind != tt.kind || n.count != len(tt.cells) {
				t.Fatalf("node kind and count = %d, %d, want %d, %d", n.kind, n.count, tt.kind, len(tt.cells))
			}

			for i, want := range tt.cells {
				got, err := n.cell(i)
				if err != nil {
					t.Fatal(err)
				}

				if !bytes.Equal(got.key, want.key) || !bytes.Equal(got.value, want.value) || got.child != want.child || got.ref != want.ref {
					t.Errorf("cell %d = %+v, want %+v", i, got, want)
				}
			}
		})
	}
}

func Test_node_search(t *testing.T) {
	var p page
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

func Test_node_searchSkipsUnrelatedCells(t *testing.T) {
	var p page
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

func Test_node_childIndex(t *testing.T) {
	var p page
	n := packTestNode(t, &p, nodeBranch, []cell{
		{key: []byte("blue"), child: dataStart},
		{key: []byte("cyan"), child: dataStart + pageSize},
		{key: []byte("green"), child: dataStart + 2*pageSize},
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
		change func(*page)
	}{
		{"unknown kind", func(p *page) { p[0] = 0 }},
		{"free space outside page", func(p *page) { binary.LittleEndian.PutUint16(p[3:], pageSize+1) }},
		{"directory overlaps cells", func(p *page) { binary.LittleEndian.PutUint16(p[1:], pageSize) }},
		{"empty count with occupied cells", func(p *page) { binary.LittleEndian.PutUint16(p[1:], 0) }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var p page
			packTestNode(t, &p, nodeLeaf, []cell{{key: []byte("x")}})
			tt.change(&p)
			if _, err := makeNode(&p); !errors.Is(err, errInvalidNode) {
				t.Errorf("makeNode error = %v, want %v", err, errInvalidNode)
			}
		})
	}
}

func Test_node_cellInvalidData(t *testing.T) {
	var tests = []struct {
		name   string
		change func(*page, int)
	}{
		{
			"offset inside directory",
			func(p *page, _ int) { binary.LittleEndian.PutUint16(p[nodeHeaderSize+hintSize:], nodeHeaderSize) },
		},
		{"key extends beyond cell", func(p *page, start int) { binary.LittleEndian.PutUint16(p[start:], 16) }},
		{"inline length exceeds body", func(p *page, start int) { p[start+keyLengthSize+1] = 2 }},
		{"external body too short", func(p *page, start int) { p[start+keyLengthSize+1] = externalFlag }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var p page
			n := packTestNode(t, &p, nodeLeaf, []cell{{key: []byte("x"), value: []byte("v")}})
			tt.change(&p, n.cellOffset(0))
			if _, err := n.cell(0); !errors.Is(err, errInvalidNode) {
				t.Errorf("cell(0) error = %v, want %v", err, errInvalidNode)
			}
		})
	}
}

func packTestNode(t *testing.T, p *page, kind nodeType, cells []cell) (n node) {
	t.Helper()
	if err := packNode(p, kind, cells); err != nil {
		t.Fatal(err)
	}

	n, err := makeNode(p)
	if err != nil {
		t.Fatal(err)
	}

	return n
}
