package tree

type cursorFrame struct {
	node   Node
	offset uint64
	next   int
}
