package kura

// valueRef identifies an external record by its byte offset and raw value size.
// A zero length marks an inline value. The first external offset may be zero.
type valueRef struct {
	offset uint64
	length uint32
}
