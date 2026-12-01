package valuelog

// Ref identifies an external record by its byte offset and raw value size.
// A zero length marks an inline value. The first external offset may be zero.
type Ref struct {
	Offset uint64
	Length uint32
}
