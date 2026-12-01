package kura

// snapshot pairs a committed root with the generation that owns its offsets.
type snapshot struct {
	generation *generation
	root       uint64
}

func (s *snapshot) get(key []byte) (value []byte, err error) {
	var offset = s.root
	for offset != 0 {
		n, err := s.generation.readNode(offset)
		if err != nil {
			return nil, err
		}

		if n.kind == nodeLeaf {
			i, found, err := n.search(key)
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, ErrNotFound
			}

			c, err := n.cell(i)
			if err != nil {
				return nil, err
			}

			return s.generation.readValue(c)
		}

		i, err := n.childIndex(key)
		if err != nil {
			return nil, err
		}

		if offset, err = n.child(i, offset); err != nil {
			return nil, err
		}
	}

	return nil, ErrNotFound
}
