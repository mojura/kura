package kura

import "github.com/mojura/kura/internal/valuelog"

type deltaEntry struct {
	keyOff int
	keyLen int
	valOff int
	valLen int
	ref    valuelog.Ref
	hasRef bool
	remove bool
}
