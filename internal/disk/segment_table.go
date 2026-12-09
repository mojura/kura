package disk

const (
	segmentShift = 22
	segmentSize  = 1 << segmentShift
	segmentMask  = segmentSize - 1
)

// segmentTable stores an immutable prefix of read-only mapped index segments
// indexed by offset >> segmentShift.
type segmentTable [][]byte
