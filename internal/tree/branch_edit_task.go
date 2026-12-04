package tree

type branchEditTask struct {
	subID      uint8
	childIdx   int
	mutStart   int
	mutEnd     int
	left       cell
	right      cell
	extraStart int
	extraCount int
	changed    bool
}
