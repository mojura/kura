package valuelog

const maxBatchBytes = 1 << 20

// MakeBatch starts a batch for the log's single writer.
func MakeBatch(log *Log) (b Batch) {
	b.log = log
	return b
}

// Batch groups adjacent value records from one commit. Flush and sync the log
// before publishing its references. Call Reset before reusing the batch,
// including after an error.
type Batch struct {
	log     *Log
	records []byte
}

// Reset prepares the batch for a new commit while reusing its buffer.
func (b *Batch) Reset(log *Log) {
	b.log = log
	b.records = b.records[:0]
}

// Append stages a record and returns its eventual location in the log.
func (b *Batch) Append(key, value []byte) (ref Ref, err error) {
	var offset = b.log.Size() + uint64(len(b.records))
	var length int
	if length, err = recordLength(offset, key, value); err != nil {
		return ref, err
	}

	if length > maxBatchBytes-len(b.records) {
		if err = b.Flush(); err != nil {
			return ref, err
		}
		if length > maxBatchBytes {
			return b.log.appendRecord(offset, length, key, value)
		}
	}

	var start = len(b.records)
	var end = start + length
	if end > cap(b.records) {
		var capacity = min(max(end, 2*cap(b.records)), maxBatchBytes)
		var records = make([]byte, start, capacity)
		copy(records, b.records)
		b.records = records
	}
	b.records = b.records[:end]
	encodeRecord(b.records[start:], key, value)
	return Ref{Offset: offset, Length: uint32(len(value))}, nil
}

// Flush writes the staged records without syncing the log.
func (b *Batch) Flush() (err error) {
	if len(b.records) == 0 {
		return nil
	}

	var records = b.records
	b.records = b.records[:0]
	return b.log.writeRecords(b.log.Size(), records)
}
