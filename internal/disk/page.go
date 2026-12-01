package disk

const (
	// PageSize is the fixed size of index and metadata pages.
	PageSize = 4096
	// DataStart is the first offset after the two metadata pages.
	DataStart = 2 * PageSize
)

// Page is an immutable index block after it has been published.
type Page [PageSize]byte
