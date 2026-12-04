package kura

type batchEntry struct {
	keyOff int
	keyLen int
	valOff int
	valLen int
	remove bool
}
