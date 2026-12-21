package kura

const defaultBulkSortBufferBytes int64 = 64 << 20

// BulkOptions configures Store.BulkReplaceWithOptions.
type BulkOptions struct {
	// SortBufferBytes bounds the in-memory sort buffer before spilling a
	// sorted run to a temporary file on disk. Values <= 0 default to 64 MiB.
	SortBufferBytes int64
}
