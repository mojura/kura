package kura

import "github.com/mojura/kura/internal/tree"

// snapshot pairs a committed root with the generation and epoch that own its offsets.
type snapshot struct {
	generation *generation
	epoch      *readEpoch
	epochTag   uint64
	root       uint64
}

func (s *snapshot) lookup(key []byte) (entry tree.Entry, err error) {
	var found bool
	if entry, found, err = s.generation.read.Get(s.root, key); err != nil {
		return entry, err
	}
	if !found {
		return entry, ErrNotFound
	}

	return entry, nil
}

func (s *snapshot) get(key []byte, verifyChecksum bool) (value []byte, err error) {
	var entry tree.Entry
	if entry, err = s.lookup(key); err != nil {
		return nil, err
	}

	return s.generation.readValue(entry, verifyChecksum)
}
