package disk

// MakePageAllocator constructs a PageAllocator from free page offsets before
// bumping nextOffset.
func MakePageAllocator(free []uint64, nextOffset uint64) (a PageAllocator) {
	if len(free) > 0 {
		var buf = make([]uint64, len(free))
		copy(buf, free)
		a.runs, _ = mergeFreeRuns(nil, nil, buf)
	}
	a.nextOffset = nextOffset
	return a
}

func makePageAllocator(runs []pageRun, nextOffset uint64) (a PageAllocator) {
	a.runs = runs
	a.nextOffset = nextOffset
	return a
}

// PageAllocator assigns physical page offsets for one commit without mutating
// the index file's committed state.
type PageAllocator struct {
	runs       []pageRun
	cur        pageRun
	nextOffset uint64
}

// Next returns the next available physical page offset.
func (a *PageAllocator) Next() (offset uint64) {
	if a.cur.count == 0 {
		switch n := len(a.runs); n {
		case 0:
			offset = a.nextOffset
			a.nextOffset += PageSize
			return offset
		default:
			a.cur = a.runs[n-1]
			a.runs = a.runs[:n-1]
		}
	}

	offset = a.cur.start
	a.cur.start += PageSize
	a.cur.count--
	return offset
}
