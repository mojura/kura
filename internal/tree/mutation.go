package tree

import "github.com/mojura/kura/internal/valuelog"

// Mutation sets or removes a single key in an edit. When HasRef is true, Ref
// points to an already-written value-log record and Value is ignored.
type Mutation struct {
	Key    []byte
	Value  []byte
	Ref    valuelog.Ref
	HasRef bool
	Remove bool
}
