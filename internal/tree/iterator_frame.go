package tree

type iteratorFrame struct {
	node   Node
	offset uint64
	next   int
}
