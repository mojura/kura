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

func Test_Node_get(t *testing.T) {
	var p disk.Page
	var n = packTestNode(t, &p, nodeLeaf, []cell{
		{key: []byte("alpha"), value: []byte("one")},
		{key: []byte("beta"), value: []byte("two")},
		{key: []byte("gamma"), value: []byte("three")},
	})

	var entry, found, err = n.get([]byte("beta"))
	if err != nil || !found || !bytes.Equal(entry.Value, []byte("two")) {
		t.Fatalf("get(beta) = (%+v, %t, %v)", entry, found, err)
	}

	if _, found, err = n.get([]byte("delta")); err != nil || found {
		t.Fatalf("get(delta) = (%t, %v), want (false, nil)", found, err)
	}

	// Corrupt value flag on "beta" (slot 1) -> decodeValue error.
	var betaOff = n.cellOffset(1)
	p[betaOff+keyLengthSize+len("beta")] = 99
	if _, _, err = n.get([]byte("beta")); !errors.Is(err, errInvalidNode) {
		t.Fatalf("get(corrupt value) = %v, want %v", err, errInvalidNode)
	}

	// Corrupt slot 1 offset -> searchParts error.
	binary.LittleEndian.PutUint16(p[nodeHeaderSize+slotSize+hintSize:], 0)
	if _, _, err = n.get([]byte("beta")); !errors.Is(err, errInvalidNode) {
		t.Fatalf("get(corrupt slot) = %v, want %v", err, errInvalidNode)
	}
}

func Test_Node_entry(t *testing.T) {
	var p disk.Page
	var n = packTestNode(t, &p, nodeLeaf, []cell{
		{key: []byte("alpha"), value: []byte("one")},
	})

	var entry, err = n.entry(0)
	if err != nil || !bytes.Equal(entry.Key, []byte("alpha")) || !bytes.Equal(entry.Value, []byte("one")) {
		t.Fatalf("entry(0) = (%+v, %v)", entry, err)
	}

	if _, err = n.entry(1); !errors.Is(err, errInvalidNode) {
		t.Fatalf("entry(1) out of range = %v, want %v", err, errInvalidNode)
	}

	// Corrupt value flag on slot 0 -> decodeValue error.
	p[n.cellOffset(0)+keyLengthSize+len("alpha")] = externalFlag
	if _, err = n.entry(0); !errors.Is(err, errInvalidNode) {
		t.Fatalf("entry(corrupt value) = %v, want %v", err, errInvalidNode)
	}
}

func Test_Node_corruptBoundsAndCounts(t *testing.T) {
	var p disk.Page
	var oversized = Node{data: &p, kind: nodeLeaf, count: maxNodeSlots + 1, free: disk.PageSize}
	if _, _, _, _, err := oversized.searchParts([]byte("a")); !errors.Is(err, errInvalidNode) {
		t.Fatalf("searchParts oversized count = %v, want %v", err, errInvalidNode)
	}

	if err := oversized.decodeCells(make([]cell, maxNodeSlots+1), 0); !errors.Is(err, errInvalidNode) {
		t.Fatalf("decodeCells oversized count = %v, want %v", err, errInvalidNode)
	}

	if _, _, err := oversized.parts(0); !errors.Is(err, errInvalidNode) {
		t.Fatalf("parts oversized count = %v, want %v", err, errInvalidNode)
	}

	if off := oversized.cellOffset(maxNodeSlots); off != 0 {
		t.Fatalf("cellOffset(maxNodeSlots) = %d, want 0", off)
	}

	// childIndex / childFor on leaf.
	var leaf = packTestNode(t, &p, nodeLeaf, []cell{{key: []byte("a")}})
	if _, err := leaf.childIndex([]byte("a")); !errors.Is(err, errInvalidNode) {
		t.Fatalf("leaf.childIndex = %v, want %v", err, errInvalidNode)
	}
	if _, err := leaf.childFor([]byte("a"), disk.DataStart); !errors.Is(err, errInvalidNode) {
		t.Fatalf("leaf.childFor = %v, want %v", err, errInvalidNode)
	}

	// childIndex and childFor on branch with corrupt midpoint and corrupt lower-bound slot.
	var branchPage disk.Page
	var branch = packTestNode(t, &branchPage, nodeBranch, []cell{
		{key: []byte("a"), child: disk.DataStart},
		{key: []byte("c"), child: disk.DataStart + disk.PageSize},
		{key: []byte("e"), child: disk.DataStart + 2*disk.PageSize},
	})

	var slot0Copy = branchPage
	binary.LittleEndian.PutUint16(slot0Copy[nodeHeaderSize+hintSize:], 0)
	var badSlot0, err = makeNode(&slot0Copy)
	if err != nil {
		t.Fatal(err)
	}

	// Query "b" misses midpoint "c", falls back to slot 0, and fails in n.parts(0).
	if _, err = badSlot0.childFor([]byte("b"), disk.DataStart+3*disk.PageSize); !errors.Is(err, errInvalidNode) {
		t.Fatalf("childFor corrupt lower bound = %v, want %v", err, errInvalidNode)
	}

	// Corrupt midpoint slot 1 -> searchParts fails for both childIndex and childFor.
	binary.LittleEndian.PutUint16(branchPage[nodeHeaderSize+slotSize+hintSize:], 0)
	if _, err = branch.childIndex([]byte("c")); !errors.Is(err, errInvalidNode) {
		t.Fatalf("childIndex corrupt midpoint = %v, want %v", err, errInvalidNode)
	}
	if _, err = branch.childFor([]byte("c"), disk.DataStart+3*disk.PageSize); !errors.Is(err, errInvalidNode) {
		t.Fatalf("childFor corrupt midpoint = %v, want %v", err, errInvalidNode)
	}

	// entryWithEnd and partsWithBounds keyStart > end and keyLength > len(cell).
	var leafPage disk.Page
	var entryLeaf = packTestNode(t, &leafPage, nodeLeaf, []cell{{key: []byte("alpha"), value: []byte("one")}})
	var start = entryLeaf.cellOffset(0)
	if _, _, err = entryLeaf.entryWithEnd(0, start+1); !errors.Is(err, errInvalidNode) {
		t.Fatalf("entryWithEnd keyStart > end = %v, want %v", err, errInvalidNode)
	}
	if _, _, err = entryLeaf.partsWithBounds(0, start, start+1); !errors.Is(err, errInvalidNode) {
		t.Fatalf("partsWithBounds keyStart > end = %v, want %v", err, errInvalidNode)
	}

	binary.LittleEndian.PutUint16(leafPage[start:], 200)
	if _, _, err = entryLeaf.entryWithEnd(0, disk.PageSize); !errors.Is(err, errInvalidNode) {
		t.Fatalf("entryWithEnd keyLength > len(cell) = %v, want %v", err, errInvalidNode)
	}
}

func Test_Node_decodeCells_corrupt(t *testing.T) {
	t.Run("mismatched dst length", func(t *testing.T) {
		var p disk.Page
		var n = packTestNode(t, &p, nodeLeaf, []cell{{key: []byte("a")}})
		if err := n.decodeCells(nil, 0); !errors.Is(err, errInvalidNode) {
			t.Fatalf("decodeCells(len mismatch) = %v, want %v", err, errInvalidNode)
		}
	})

	t.Run("leaf corruption", func(t *testing.T) {
		var tests = []struct {
			name    string
			cells   []cell
			corrupt func(*disk.Page, Node)
		}{
			{
				name:  "slot offset below free",
				cells: []cell{{key: []byte("a"), value: []byte("1")}},
				corrupt: func(p *disk.Page, n Node) {
					binary.LittleEndian.PutUint16(p[nodeHeaderSize+hintSize:], uint16(n.free-1))
				},
			},
			{
				name:  "last cell start not equal to free",
				cells: []cell{{key: []byte("a"), value: []byte("1")}, {key: []byte("b"), value: []byte("2")}},
				corrupt: func(p *disk.Page, n Node) {
					binary.LittleEndian.PutUint16(p[nodeHeaderSize+slotSize+hintSize:], uint16(n.free+1))
				},
			},
			{
				name:  "keyStart beyond end",
				cells: []cell{{key: []byte("a"), value: []byte("1")}},
				corrupt: func(p *disk.Page, _ Node) {
					var newFree = disk.PageSize - 1
					binary.LittleEndian.PutUint16(p[3:5], uint16(newFree))
					binary.LittleEndian.PutUint16(p[nodeHeaderSize+hintSize:], uint16(newFree))
				},
			},
			{
				name:  "keyLength exceeds cell",
				cells: []cell{{key: []byte("a"), value: []byte("1")}},
				corrupt: func(p *disk.Page, n Node) {
					binary.LittleEndian.PutUint16(p[n.cellOffset(0):], 100)
				},
			},
			{
				name:  "body missing value flag",
				cells: []cell{{key: []byte("a"), value: []byte("1")}},
				corrupt: func(p *disk.Page, n Node) {
					// Set keyLength to consume the entire raw cell, leaving empty body.
					var rawLen = disk.PageSize - n.cellOffset(0) - keyLengthSize
					binary.LittleEndian.PutUint16(p[n.cellOffset(0):], uint16(rawLen))
				},
			},
			{
				name:  "external ref length at inline limit",
				cells: []cell{{key: []byte("a"), ref: valuelog.Ref{Offset: 100, Length: valuelog.InlineLimit + 1}}},
				corrupt: func(p *disk.Page, n Node) {
					var lenAt = n.cellOffset(0) + keyLengthSize + len("a") + valueFlagSize + 8
					binary.LittleEndian.PutUint32(p[lenAt:], valuelog.InlineLimit)
				},
			},
			{
				name:  "invalid inline flag",
				cells: []cell{{key: []byte("a"), value: []byte("1")}},
				corrupt: func(p *disk.Page, n Node) {
					p[n.cellOffset(0)+keyLengthSize+len("a")] = 10
				},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				var p disk.Page
				var n = packTestNode(t, &p, nodeLeaf, tt.cells)
				tt.corrupt(&p, n)
				var err error
				if n, err = makeNode(&p); err != nil {
					t.Fatalf("makeNode failed unexpectedly: %v", err)
				}

				var dst = make([]cell, n.count)
				if err = n.decodeCells(dst, 0); !errors.Is(err, errInvalidNode) {
					t.Fatalf("decodeCells() = %v, want %v", err, errInvalidNode)
				}
			})
		}
	})

	t.Run("branch corruption", func(t *testing.T) {
		const parent = disk.DataStart + 10*disk.PageSize
		var tests = []struct {
			name    string
			cells   []cell
			corrupt func(*disk.Page, Node)
		}{
			{
				name:  "slot offset below free",
				cells: []cell{{child: disk.DataStart}},
				corrupt: func(p *disk.Page, n Node) {
					binary.LittleEndian.PutUint16(p[nodeHeaderSize+hintSize:], uint16(n.free-1))
				},
			},
			{
				name:  "keyStart beyond end",
				cells: []cell{{child: disk.DataStart}},
				corrupt: func(p *disk.Page, _ Node) {
					var newFree = disk.PageSize - 1
					binary.LittleEndian.PutUint16(p[3:5], uint16(newFree))
					binary.LittleEndian.PutUint16(p[nodeHeaderSize+hintSize:], uint16(newFree))
				},
			},
			{
				name:  "keyLength exceeds cell",
				cells: []cell{{key: []byte("a"), child: disk.DataStart}},
				corrupt: func(p *disk.Page, n Node) {
					binary.LittleEndian.PutUint16(p[n.cellOffset(0):], 100)
				},
			},
			{
				name:  "body length not equal to childSize",
				cells: []cell{{key: []byte("abcd"), child: disk.DataStart}},
				corrupt: func(p *disk.Page, n Node) {
					binary.LittleEndian.PutUint16(p[n.cellOffset(0):], 6)
				},
			},
			{
				name:  "invalid child offset",
				cells: []cell{{child: disk.DataStart}},
				corrupt: func(p *disk.Page, n Node) {
					var childAt = n.cellOffset(0) + keyLengthSize
					binary.LittleEndian.PutUint64(p[childAt:], disk.PageSize)
				},
			},
			{
				name:  "self cycle child offset",
				cells: []cell{{child: disk.DataStart}},
				corrupt: func(p *disk.Page, n Node) {
					var childAt = n.cellOffset(0) + keyLengthSize
					binary.LittleEndian.PutUint64(p[childAt:], parent)
				},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				var p disk.Page
				var n = packTestNode(t, &p, nodeBranch, tt.cells)
				tt.corrupt(&p, n)
				var err error
				if n, err = makeNode(&p); err != nil {
					t.Fatalf("makeNode failed unexpectedly: %v", err)
				}

				var dst = make([]cell, n.count)
				if err = n.decodeCells(dst, parent); !errors.Is(err, errInvalidNode) {
					t.Fatalf("decodeCells() = %v, want %v", err, errInvalidNode)
				}
			})
		}
	})
}

func Test_Reader_Get_errors(t *testing.T) {
	var readErr = errors.New("read failed")
	var emptyRead Reader = func(uint64) (*disk.Page, error) {
		return nil, readErr
	}

	if entry, found, err := emptyRead.Get(0, []byte("k")); err != nil || found || entry.Key != nil {
		t.Fatalf("Get(0) = (%+v, %t, %v), want zero not-found", entry, found, err)
	}

	if _, _, err := emptyRead.Get(disk.DataStart, []byte("k")); !errors.Is(err, readErr) {
		t.Fatalf("Get(read error) = %v, want %v", err, readErr)
	}

	var badHeaderPage disk.Page
	var badHeaderRead Reader = func(uint64) (*disk.Page, error) {
		return &badHeaderPage, nil
	}

	if _, _, err := badHeaderRead.Get(disk.DataStart, []byte("k")); !errors.Is(err, errInvalidNode) {
		t.Fatalf("Get(invalid header) = %v, want %v", err, errInvalidNode)
	}

	var corruptLeafPage disk.Page
	var leaf = packTestNode(t, &corruptLeafPage, nodeLeaf, []cell{{key: []byte("k"), value: []byte("v")}})
	corruptLeafPage[leaf.cellOffset(0)+keyLengthSize+len("k")] = 99
	var corruptLeafRead Reader = func(uint64) (*disk.Page, error) {
		return &corruptLeafPage, nil
	}

	if _, _, err := corruptLeafRead.Get(disk.DataStart, []byte("k")); !errors.Is(err, errInvalidNode) {
		t.Fatalf("Get(corrupt leaf value) = %v, want %v", err, errInvalidNode)
	}

	var corruptBranchPage disk.Page
	packTestNode(t, &corruptBranchPage, nodeBranch, []cell{{child: disk.DataStart}})
	var corruptBranchRead Reader = func(uint64) (*disk.Page, error) {
		return &corruptBranchPage, nil
	}

	if _, _, err := corruptBranchRead.Get(disk.DataStart, []byte("k")); !errors.Is(err, errInvalidNode) {
		t.Fatalf("Get(self cycle) = %v, want %v", err, errInvalidNode)
	}
}
