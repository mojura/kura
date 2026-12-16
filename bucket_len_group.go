package kura

type bucketLenGroup struct {
	nameLen int
	prefix  []byte
	end     []byte
	cur     []byte
	hasCur  bool
}
