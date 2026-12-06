package disk

import (
	"encoding/binary"
	"hash/crc32"
)

const (
	metaMagicPrefix = "KURA"
	metaMagic       = "KURA0002"
)

// Metadata identifies a published root and its committed page extent.
type Metadata struct {
	TxID      uint64
	Root      uint64
	PageCount uint64
}

func (m Metadata) encode(p *Page) {
	copy(p[:8], metaMagic)
	binary.LittleEndian.PutUint64(p[8:16], m.TxID)
	binary.LittleEndian.PutUint64(p[16:24], m.Root)
	binary.LittleEndian.PutUint64(p[24:32], m.PageCount)
	binary.LittleEndian.PutUint32(p[32:36], crc32.ChecksumIEEE(p[:32]))
}

func (m *Metadata) decode(p *Page, physicalPageCount uint64) (valid bool) {
	if string(p[:8]) != metaMagic || binary.LittleEndian.Uint32(p[32:36]) != crc32.ChecksumIEEE(p[:32]) {
		return false
	}

	var candidate = Metadata{
		TxID:      binary.LittleEndian.Uint64(p[8:16]),
		Root:      binary.LittleEndian.Uint64(p[16:24]),
		PageCount: binary.LittleEndian.Uint64(p[24:32]),
	}
	if !candidate.valid(physicalPageCount) {
		return false
	}

	*m = candidate
	return true
}

func (m Metadata) valid(physicalPageCount uint64) (valid bool) {
	if m.PageCount < 2 || m.PageCount > physicalPageCount {
		return false
	}

	if m.Root == 0 {
		return true
	}

	return m.Root >= DataStart && m.Root%PageSize == 0 && m.Root/PageSize < m.PageCount
}

func hasUnsupportedMagic(p *Page) (magic string, ok bool) {
	if string(p[:4]) != metaMagicPrefix {
		return "", false
	}

	for _, b := range p[4:8] {
		if b < '0' || b > '9' {
			return "", false
		}
	}

	magic = string(p[:8])
	if magic == metaMagic {
		return "", false
	}

	return magic, true
}
