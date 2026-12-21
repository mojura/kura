package kura

type bulkMergeSource struct {
	reader *bulkRunReader
	mem    []bulkRecord
	idx    int
	cur    bulkRecord
}

func (s *bulkMergeSource) advance() (ok bool, err error) {
	if s.reader != nil {
		s.cur, ok, err = s.reader.next()
		return ok, err
	}

	if s.idx >= len(s.mem) {
		return false, nil
	}

	s.cur = s.mem[s.idx]
	s.idx++
	return true, nil
}
