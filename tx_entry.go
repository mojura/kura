package kura

import "github.com/mojura/kura/internal/valuelog"

type txEntry struct {
	value  []byte
	ref    valuelog.Ref
	hasRef bool
	remove bool
}
