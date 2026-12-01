package tree

// Mutation sets or removes a single key in an edit.
type Mutation struct {
	Key    []byte
	Value  []byte
	Remove bool
}
