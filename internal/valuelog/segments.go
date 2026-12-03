package valuelog

// segmentTable stores an immutable prefix of read-only mapped value-log
// segments indexed by offset >> segmentShift.
type segmentTable [][]byte
