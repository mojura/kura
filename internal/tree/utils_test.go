package tree

import (
	"bytes"
	"errors"
	"testing"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/valuelog"
)

func Test_packNode_encoding(t *testing.T) {
	var p disk.Page
	var cells = []cell{
		{key: []byte("ab"), value: []byte("xy")},
		{key: []byte("abcd"), ref: valuelog.Ref{Offset: 0x0102030405060708, Length: 512}},
	}
	if err := packNode(&p, nodeLeaf, cells); err != nil {
		t.Fatal(err)
	}

	var sections = []struct {
		start int
		want  []byte
	}{
		{0, []byte{byte(nodeLeaf), 2, 0, 0xe6, 0x0f, 0, 0, 0}},
		{8, []byte{'a', 'b', 0, 0, 0xf9, 0x0f, 'a', 'b', 'c', 'd', 0xe6, 0x0f}},
		{4070, []byte{4, 0, 'a', 'b', 'c', 'd', 0x80, 8, 7, 6, 5, 4, 3, 2, 1, 0, 2, 0, 0}},
		{4089, []byte{2, 0, 'a', 'b', 2, 'x', 'y'}},
	}
	for _, section := range sections {
		if got := p[section.start : section.start+len(section.want)]; !bytes.Equal(got, section.want) {
			t.Errorf("bytes at %d = %x, want %x", section.start, got, section.want)
		}
	}
}

func Test_upsertCell(t *testing.T) {
	var cells []cell
	cells = upsertCell(cells, cell{key: []byte("b"), value: []byte("old")})
	cells = upsertCell(cells, cell{key: []byte("d")})
	cells = upsertCell(cells, cell{key: []byte("c")})
	cells = upsertCell(cells, cell{key: []byte("a")})
	cells = upsertCell(cells, cell{key: []byte("b"), ref: valuelog.Ref{Length: 512}})

	var p disk.Page
	n := packTestNode(t, &p, nodeLeaf, cells)
	if n.count != 4 {
		t.Fatalf("cell count = %d, want 4", n.count)
	}

	for i, want := range "abcd" {
		c, err := n.cell(i)
		if err != nil {
			t.Fatal(err)
		}

		if string(c.key) != string(want) {
			t.Errorf("cell %d key = %q, want %q", i, c.key, want)
		}

		if want == 'b' && (len(c.value) != 0 || c.ref.Length != 512) {
			t.Errorf("replacement value = %q and %+v, want external value of length 512", c.value, c.ref)
		}
	}
}

func Test_splitCells(t *testing.T) {
	var tests = []struct {
		name string
		kind nodeType
	}{
		{"leaf", nodeLeaf},
		{"branch", nodeBranch},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(subtest *testing.T) {
			var cells []cell
			for i := byte(0); i < 10; i++ {
				var c = cell{key: []byte{i}}
				if i < 3 {
					c.key = bytes.Repeat(c.key, MaxKeySize)
				}

				switch tt.kind {
				case nodeBranch:
					c.child = uint64(disk.DataStart + int(i)*disk.PageSize)
				default:
					c.value = bytes.Repeat([]byte{i}, valuelog.InlineLimit)
				}

				cells = append(cells, c)
			}

			var p disk.Page
			if err := packNode(&p, tt.kind, cells); !errors.Is(err, errNodeTooLarge) {
				subtest.Fatalf("oversized pack error = %v, want %v", err, errNodeTooLarge)
			}

			if nodeSize(tt.kind, cells[:len(cells)/2]) <= disk.PageSize {
				subtest.Fatal("test cells fit an equal-count split")
			}

			i, err := splitCells(tt.kind, cells)
			if err != nil {
				subtest.Fatal(err)
			}

			if i != 2 {
				subtest.Fatalf("byte split = %d, want 2", i)
			}

			left := packTestNode(subtest, &p, tt.kind, cells[:i])
			var rightPage disk.Page
			right := packTestNode(subtest, &rightPage, tt.kind, cells[i:])
			if left.count != i || right.count != len(cells)-i {
				subtest.Fatalf("split counts = %d, %d, want %d, %d", left.count, right.count, i, len(cells)-i)
			}

			if got := left.free - nodeHeaderSize - left.count*slotSize; got != disk.PageSize-nodeSize(tt.kind, cells[:i]) {
				subtest.Errorf("left page free bytes = %d, want %d", got, disk.PageSize-nodeSize(tt.kind, cells[:i]))
			}
		})
	}
}

func Test_packNode_invalidCells(t *testing.T) {
	var tests = []struct {
		name  string
		kind  nodeType
		cells []cell
	}{
		{"unordered keys", nodeLeaf, []cell{{key: []byte("b")}, {key: []byte("a")}}},
		{"duplicate keys", nodeLeaf, []cell{{}, {}}},
		{"key too large", nodeLeaf, []cell{{key: make([]byte, MaxKeySize+1)}}},
		{"inline value too large", nodeLeaf, []cell{{value: make([]byte, valuelog.InlineLimit+1)}}},
		{"external value too small", nodeLeaf, []cell{{ref: valuelog.Ref{Length: 64}}}},
		{"metadata child offset", nodeBranch, []cell{{child: disk.PageSize}}},
		{"empty branch", nodeBranch, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(subtest *testing.T) {
			var p = disk.Page{1, 2, 3}
			if err := packNode(&p, tt.kind, tt.cells); !errors.Is(err, errInvalidNode) {
				subtest.Errorf("pack error = %v, want %v", err, errInvalidNode)
			}

			if p != (disk.Page{1, 2, 3}) {
				subtest.Error("failed pack changed the destination page")
			}
		})
	}
}

func Test_packSortedNode(t *testing.T) {
	var cases = []struct {
		name  string
		kind  nodeType
		cells []cell
	}{
		{name: "empty leaf", kind: nodeLeaf},
		{
			name: "leaf",
			kind: nodeLeaf,
			cells: []cell{
				{key: []byte("ab"), value: []byte("xy")},
				{key: []byte("abcd"), ref: valuelog.Ref{Offset: 0x0102030405060708, Length: 512}},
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

	for _, tt := range cases {
		t.Run(tt.name, func(subtest *testing.T) {
			var want, got disk.Page
			for i := range got {
				got[i] = 0xff
			}

			if err := packNode(&want, tt.kind, tt.cells); err != nil {
				subtest.Fatal(err)
			}

			if err := packSortedNode(&got, tt.kind, tt.cells, nodeSize(tt.kind, tt.cells)); err != nil {
				subtest.Fatal(err)
			}

			if got != want {
				subtest.Fatal("packSortedNode output differs from packNode")
			}
		})
	}

	var p disk.Page
	if err := packSortedNode(&p, nodeBranch, nil, nodeHeaderSize); !errors.Is(err, errInvalidNode) {
		t.Fatalf("empty branch error = %v, want %v", err, errInvalidNode)
	}

	if err := packSortedNode(&p, nodeLeaf, []cell{{key: make([]byte, MaxKeySize+1)}}, nodeHeaderSize+slotSize+keyLengthSize+MaxKeySize+1+valueFlagSize); !errors.Is(err, errInvalidNode) {
		t.Fatalf("oversized key error = %v, want %v", err, errInvalidNode)
	}

	if err := packSortedNode(&p, nodeLeaf, nil, disk.PageSize+1); !errors.Is(err, errNodeTooLarge) {
		t.Fatalf("oversized usedSize error = %v, want %v", err, errNodeTooLarge)
	}
}

func packTestNode(t *testing.T, p *disk.Page, kind nodeType, cells []cell) (n Node) {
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

func makeCursorFixture(t testing.TB) (read Reader, root uint64, cells []cell) {
	t.Helper()
	const leafKeys = 16
	var (
		pages [7]disk.Page
		keys  [4 * leafKeys][2]byte
		value = bytes.Repeat([]byte{1}, 32)
	)

	cells = make([]cell, len(keys))
	for i := 1; i < len(cells); i++ {
		keys[i] = [2]byte{byte(i * 4), 0xff}
		cells[i] = cell{key: keys[i][:], value: value}
		if i%8 == 0 {
			cells[i].value = nil
			cells[i].ref = valuelog.Ref{Offset: uint64(i), Length: 512}
		}
	}

	for i := range 4 {
		if err := packNode(&pages[i], nodeLeaf, cells[i*leafKeys:(i+1)*leafKeys]); err != nil {
			t.Fatal(err)
		}
	}

	for i := range 2 {
		var branch = []cell{
			{child: disk.DataStart + uint64(2*i)*disk.PageSize},
			{key: cells[(2*i+1)*leafKeys].key, child: disk.DataStart + uint64(2*i+1)*disk.PageSize},
		}
		if err := packNode(&pages[4+i], nodeBranch, branch); err != nil {
			t.Fatal(err)
		}
	}

	var branches = []cell{
		{child: disk.DataStart + 4*disk.PageSize},
		{key: cells[2*leafKeys].key, child: disk.DataStart + 5*disk.PageSize},
	}
	if err := packNode(&pages[6], nodeBranch, branches); err != nil {
		t.Fatal(err)
	}

	read = func(offset uint64) (*disk.Page, error) {
		if !disk.ValidOffset(offset) || offset >= disk.DataStart+uint64(len(pages))*disk.PageSize {
			return nil, errInvalidNode
		}
		return &pages[(offset-disk.DataStart)/disk.PageSize], nil
	}
	return read, disk.DataStart + 6*disk.PageSize, cells
}
