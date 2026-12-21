package kura

import "github.com/mojura/kura/internal/valuelog"

type txOverlayEntry struct {
	key    []byte
	value  []byte
	ref    valuelog.Ref
	hasRef bool
	remove bool
}
