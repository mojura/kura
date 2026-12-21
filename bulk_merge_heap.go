package kura

type bulkMergeHeap []*bulkMergeSource

func (h bulkMergeHeap) Len() (n int) {
	return len(h)
}

func (h bulkMergeHeap) Less(i, j int) (less bool) {
	return compareBulkRecords(h[i].cur, h[j].cur) < 0
}

func (h bulkMergeHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
}

func (h *bulkMergeHeap) Push(x any) {
	*h = append(*h, x.(*bulkMergeSource))
}

func (h *bulkMergeHeap) Pop() (out any) {
	var (
		old = *h
		n   = len(old)
	)

	out = old[n-1]
	old[n-1] = nil
	*h = old[:n-1]
	return out
}
