package disk

import (
	"encoding/binary"
	"hash/crc32"
)

const (
	metaMagicPrefix = "KURA"
	metaMagic       = "KURA0002"
	garbageMagic    = "GC01"
)

// Metadata identifies a published root and its committed page extent.
type Metadata struct {
	TxID      uint64
	Root      uint64
	PageCount uint64

	// Compaction hints only. Neither count identifies a reusable offset.
	DeadPages      uint64
	DeadValueBytes uint64
}

func (m Metadata) encode(p *Page) {
	copy(p[:8], metaMagic)
	binary.LittleEndian.PutUint64(p[8:16], m.TxID)
	binary.LittleEndian.PutUint64(p[16:24], m.Root)
	binary.LittleEndian.PutUint64(p[24:32], m.PageCount)
	var checksum = crc32.ChecksumIEEE(p[:32])
	binary.LittleEndian.PutUint32(p[32:36], checksum)

	// Keep the original header readable by older binaries. A separate
	// checksum binds the optional counters to this exact root and extent.
	copy(p[36:40], garbageMagic)
	binary.LittleEndian.PutUint64(p[40:48], m.DeadPages)
	binary.LittleEndian.PutUint64(p[48:56], m.DeadValueBytes)
	binary.LittleEndian.PutUint32(p[56:60], crc32.Update(checksum, crc32.IEEETable, p[36:56]))
}

func (m *Metadata) decode(p *Page, physicalPageCount uint64) (valid bool) {
	var checksum = binary.LittleEndian.Uint32(p[32:36])
	if string(p[:8]) != metaMagic || checksum != crc32.ChecksumIEEE(p[:32]) {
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

	if string(p[36:40]) == garbageMagic && binary.LittleEndian.Uint32(p[56:60]) == crc32.Update(checksum, crc32.IEEETable, p[36:56]) {
		if pages := binary.LittleEndian.Uint64(p[40:48]); pages <= candidate.PageCount-2 {
			candidate.DeadPages = pages
		}

		candidate.DeadValueBytes = binary.LittleEndian.Uint64(p[48:56])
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
