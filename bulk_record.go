package kura

import "github.com/mojura/kura/internal/valuelog"

const bulkRecordOverhead int64 = 72

type bulkRecord struct {
	key   []byte
	value []byte
	ref   valuelog.Ref
	seq   uint64
}

func (r bulkRecord) valueLogBytes() (n uint64) {
	if r.ref.Length == 0 {
		return 0
	}

	return uint64(valuelog.HeaderSize) + uint64(len(r.key)) + uint64(r.ref.Length)
}
