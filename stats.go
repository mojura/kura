package kura

// Stats reports a point-in-time snapshot of store size and lifecycle metrics.
type Stats struct {
	// TxID is the latest committed transaction ID in the active generation.
	TxID uint64
	// IndexBytes is the committed size of the active index file in bytes.
	IndexBytes int64
	// ValueLogBytes is the current size of the active value log in bytes.
	ValueLogBytes int64
	// FreeIndexBytes is the amount of recycled index space available for reuse in bytes.
	FreeIndexBytes int64
	// PinnedGenerations is the number of live and retired-but-pinned generations.
	PinnedGenerations int64
	// Compactions is the total number of completed compactions since the store opened.
	Compactions uint64
}
