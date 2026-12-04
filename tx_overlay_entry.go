package kura

type txOverlayEntry struct {
	key    []byte
	value  []byte
	remove bool
}
