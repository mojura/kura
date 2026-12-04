package tree

type nodeType byte

const (
	nodeLeaf nodeType = iota + 1
	nodeBranch
)
