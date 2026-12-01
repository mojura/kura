package kura

import (
	"encoding/binary"
	"hash/crc32"
)

const metaMagic = "KURA0001"

type superblock struct {
	txID           uint64
	rootPageOffset uint64
	pageCount      uint64
}

func (m superblock) encode(p *page) {
	copy(p[:8], metaMagic)
	binary.LittleEndian.PutUint64(p[8:16], m.txID)
	binary.LittleEndian.PutUint64(p[16:24], m.rootPageOffset)
	binary.LittleEndian.PutUint64(p[24:32], m.pageCount)
	binary.LittleEndian.PutUint32(p[32:36], crc32.ChecksumIEEE(p[:32]))
}

func (m *superblock) decode(p *page, physicalPageCount uint64) (valid bool) {
	if string(p[:8]) != metaMagic || binary.LittleEndian.Uint32(p[32:36]) != crc32.ChecksumIEEE(p[:32]) {
		return false
	}

	var candidate = superblock{
		txID:           binary.LittleEndian.Uint64(p[8:16]),
		rootPageOffset: binary.LittleEndian.Uint64(p[16:24]),
		pageCount:      binary.LittleEndian.Uint64(p[24:32]),
	}
	if !candidate.valid(physicalPageCount) {
		return false
	}

	*m = candidate
	return true
}

func (m superblock) valid(physicalPageCount uint64) (valid bool) {
	if m.pageCount < 2 || m.pageCount > physicalPageCount {
		return false
	}

	if m.rootPageOffset == 0 {
		return true
	}

	return m.rootPageOffset >= dataStart && m.rootPageOffset%pageSize == 0 && m.rootPageOffset/pageSize < m.pageCount
}
