package kura

import (
	"bytes"
	"errors"
	"testing"
)

func Test_packNode_encoding(t *testing.T) {
	var p page
	var cells = []cell{
		{key: []byte("ab"), value: []byte("xy")},
		{key: []byte("abcd"), ref: valueRef{offset: 0x0102030405060708, length: 512}},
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
	cells = upsertCell(cells, cell{key: []byte("b"), ref: valueRef{length: 512}})

	var p page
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

		if want == 'b' && (len(c.value) != 0 || c.ref.length != 512) {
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
		t.Run(tt.name, func(t *testing.T) {
			var cells []cell
			for i := byte(0); i < 10; i++ {
				var c = cell{key: []byte{i}}
				if i < 3 {
					c.key = bytes.Repeat(c.key, maxKeySize)
				}

				if tt.kind == nodeBranch {
					c.child = uint64(dataStart + int(i)*pageSize)
				} else {
					c.value = bytes.Repeat([]byte{i}, maxInlineValue)
				}

				cells = append(cells, c)
			}

			var p page
			if err := packNode(&p, tt.kind, cells); !errors.Is(err, errNodeTooLarge) {
				t.Fatalf("oversized pack error = %v, want %v", err, errNodeTooLarge)
			}

			if nodeSize(tt.kind, cells[:len(cells)/2]) <= pageSize {
				t.Fatal("test cells fit an equal-count split")
			}

			i, err := splitCells(tt.kind, cells)
			if err != nil {
				t.Fatal(err)
			}

			if i != 2 {
				t.Fatalf("byte split = %d, want 2", i)
			}

			left := packTestNode(t, &p, tt.kind, cells[:i])
			var rightPage page
			right := packTestNode(t, &rightPage, tt.kind, cells[i:])
			if left.count != i || right.count != len(cells)-i {
				t.Fatalf("split counts = %d, %d, want %d, %d", left.count, right.count, i, len(cells)-i)
			}

			if got := left.free - nodeHeaderSize - left.count*slotSize; got != pageSize-nodeSize(tt.kind, cells[:i]) {
				t.Errorf("left page free bytes = %d, want %d", got, pageSize-nodeSize(tt.kind, cells[:i]))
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
		{"key too large", nodeLeaf, []cell{{key: make([]byte, maxKeySize+1)}}},
		{"inline value too large", nodeLeaf, []cell{{value: make([]byte, maxInlineValue+1)}}},
		{"external value too small", nodeLeaf, []cell{{ref: valueRef{length: 64}}}},
		{"metadata child offset", nodeBranch, []cell{{child: pageSize}}},
		{"empty branch", nodeBranch, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var p = page{1, 2, 3}
			if err := packNode(&p, tt.kind, tt.cells); !errors.Is(err, errInvalidNode) {
				t.Errorf("pack error = %v, want %v", err, errInvalidNode)
			}

			if p != (page{1, 2, 3}) {
				t.Error("failed pack changed the destination page")
			}
		})
	}
}
