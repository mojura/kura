package tree

import (
	"bytes"
	"encoding/binary"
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
	if len(reused.dirty) != 0 || len(reused.cells) != 0 || len(reused.packed) != 0 {
		t.Fatalf("Reset did not clear lengths: dirty=%d cells=%d packed=%d", len(reused.dirty), len(reused.cells), len(reused.packed))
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
