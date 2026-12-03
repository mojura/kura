package kura

import "github.com/mojura/kura/internal/tree"

// snapshot pairs a committed root with the generation that owns its offsets.
type snapshot struct {
	generation *generation
	root       uint64
}

func (s *snapshot) get(key []byte, verifyChecksum bool) (value []byte, err error) {
	var (
		entry tree.Entry
		found bool
	)

	if entry, found, err = s.generation.read.Get(s.root, key); err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrNotFound
	}

	return s.generation.readValue(entry, verifyChecksum)
}
