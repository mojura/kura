package tree

import (
	"fmt"

	"github.com/mojura/kura/internal/disk"
)

// Reader loads an immutable page by its physical offset.
type Reader func(uint64) (*disk.Page, error)

// ReadNode loads and validates the header of an index node.
func (r Reader) ReadNode(offset uint64) (n Node, err error) {
	var p *disk.Page
	if p, err = r(offset); err != nil {
		return n, err
	}

	if n, err = makeNode(p); err != nil {
		return n, fmt.Errorf("decode tree page at offset %d: %w", offset, err)
	}

	return n, nil
}

// Get finds a key in an immutable root without resolving external values.
func (r Reader) Get(offset uint64, key []byte) (entry Entry, found bool, err error) {
	for offset != 0 {
		var n Node
		if n, err = r.ReadNode(offset); err != nil {
			return entry, false, err
		}

		if n.kind == nodeLeaf {
			return n.get(key)
		}

		var i int
		if i, err = n.childIndex(key); err != nil {
			return entry, false, err
		}

		if offset, err = n.Child(i, offset); err != nil {
			return entry, false, err
		}
	}

	return entry, false, nil
}
